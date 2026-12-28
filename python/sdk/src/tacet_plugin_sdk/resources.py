"""Version-1 segmented encrypted resources, shared with Go internal/store.

Use inherited/host-proxied streams, not filesystem paths. Each candidate gets a
fresh salt/key; writes append ciphertext only. Readers authenticate the final
record on open and every accessed record; verify() explicitly checks all data.
This codec does not provide task authorization or revoke OS handles itself.
"""
from __future__ import annotations

import hashlib
import io
import os
import struct
import threading
from contextlib import contextmanager
from typing import BinaryIO

from cryptography.exceptions import InvalidTag
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from cryptography.hazmat.primitives.kdf.hkdf import HKDF

SEGMENT_BYTES = 64 * 1024
HEADER_BYTES = 74
RECORD_BYTES = SEGMENT_BYTES + 16
MAGIC = b'TACETRES'
VERSION = 1


class ResourceError(ValueError):
    pass


def _cipher(key, salt):
    if len(key) != 32:
        raise ResourceError('RESOURCE_INVALID')
    derived = HKDF(algorithm=hashes.SHA256(), length=32, salt=salt,
                   info=b'tacet/resource/v1').derive(key)
    return AESGCM(derived)


def _nonce(sequence, final):
    return bytes([int(final), 0, 0, 0]) + struct.pack('>Q', sequence)


def _aad(header, sequence, final):
    return header + struct.pack('>Q', sequence) + bytes([int(final)])


def _write(output, data):
    view = memoryview(data)
    while view:
        count = output.write(view)
        if count is None or not 0 < count <= len(view):
            raise ResourceError('RESOURCE_WRITE_FAILED')
        view = view[count:]


def _read(source, size):
    chunks = []
    while size:
        chunk = source.read(size)
        if not chunk:
            raise ResourceError('RESOURCE_INVALID')
        chunks.append(chunk)
        size -= len(chunk)
    return b''.join(chunks)


class ResourceWriter:
    def __init__(self, output: BinaryIO, key: bytes, resource_id: str, limit: int):
        if not resource_id or len(resource_id.encode()) > 1024 or limit <= 0:
            raise ResourceError('RESOURCE_INVALID')
        self.header = MAGIC + struct.pack('>H', VERSION) + os.urandom(32) + hashlib.sha256(resource_id.encode()).digest()
        self._cipher = _cipher(key, self.header[10:42])
        self._output = output
        self._buffer = bytearray()
        self._sequence = 0
        self._written = 0
        self._limit = limit
        self._closed = False
        _write(output, self.header)

    def _segment(self, final):
        encrypted = self._cipher.encrypt(_nonce(self._sequence, final), bytes(self._buffer),
                                         _aad(self.header, self._sequence, final))
        try:
            _write(self._output, encrypted)
        except Exception:
            self._closed = True
            raise
        finally:
            self._buffer[:] = b'\0' * len(self._buffer)
            self._buffer.clear()
        self._sequence += 1

    def write(self, data):
        if self._closed:
            raise ResourceError('RESOURCE_CLOSED')
        if len(data) > self._limit - self._written:
            self._closed = True
            self._buffer[:] = b'\0' * len(self._buffer)
            self._buffer.clear()
            raise ResourceError('RESOURCE_QUOTA')
        view = memoryview(data)
        size = len(view)
        while view:
            if len(self._buffer) == SEGMENT_BYTES:
                self._segment(False)
            used = min(len(view), SEGMENT_BYTES - len(self._buffer))
            self._buffer.extend(view[:used])
            view = view[used:]
            self._written += used
        return size

    def flush(self):
        # Flushing buffered plaintext would make it impossible to mark the
        # actual final record without seeking/reusing a nonce. Only Close seals.
        if self._closed:
            raise ResourceError('RESOURCE_CLOSED')

    def close(self):
        if self._closed:
            raise ResourceError('RESOURCE_CLOSED')
        try:
            self._segment(True)
        finally:
            self._closed = True
            self._cipher = None


_PROXY_OP_SIZE = 1
_PROXY_OP_PREAD = 2
_PROXY_OP_APPEND = 3
_PROXY_STATUS_OK = 0
_PROXY_MAX_CHUNK = 1 << 20

_proxy_singleton = None
_proxy_init_lock = threading.Lock()


class _ProxyClient:
    """Host resource proxy over a dedicated pipe pair (TACET_PROXY_RFD/WFD).

    Lets a long-lived pooled worker access per-task host handles without
    receiving filesystem paths or spawning a fresh process per stage/page.
    """

    def __init__(self, rfd: int, wfd: int):
        self._r = os.fdopen(rfd, 'rb', buffering=0)
        self._w = os.fdopen(wfd, 'wb', buffering=0)
        self._lock = threading.Lock()

    def _read_exact(self, n: int) -> bytes:
        chunks = []
        rem = n
        while rem:
            chunk = self._r.read(rem)
            if not chunk:
                raise ResourceError('RESOURCE_CAPABILITY_INVALID')
            chunks.append(chunk)
            rem -= len(chunk)
        return b''.join(chunks)

    def _write_all(self, data: bytes | memoryview):
        view = memoryview(data)
        while view:
            n = self._w.write(view)
            if n is None or n <= 0:
                raise ResourceError('RESOURCE_WRITE_FAILED')
            view = view[n:]

    def _call(self, op: int, handle: int, offset: int = 0, length: int = 0, payload: bytes | memoryview = b''):
        hdr = struct.pack('>BIqI', op, handle, offset, length)
        with self._lock:
            self._write_all(hdr)
            if payload:
                self._write_all(payload)
            rhdr = self._read_exact(13)
            status, value, rlen = struct.unpack('>BqI', rhdr)
            data = self._read_exact(rlen) if rlen else b''
        if status != _PROXY_STATUS_OK:
            raise ResourceError('RESOURCE_CAPABILITY_INVALID')
        return value, data

    def size(self, handle: int) -> int:
        value, _ = self._call(_PROXY_OP_SIZE, handle)
        return value

    def pread(self, handle: int, offset: int, length: int) -> bytes:
        if length == 0:
            return b''
        _, data = self._call(_PROXY_OP_PREAD, handle, offset=offset, length=length)
        return data

    def append(self, handle: int, data: bytes | memoryview) -> int:
        view = memoryview(data)
        total = 0
        while view:
            chunk = view[:_PROXY_MAX_CHUNK]
            written, _ = self._call(_PROXY_OP_APPEND, handle, length=len(chunk), payload=chunk)
            total += written
            view = view[len(chunk):]
        return total


def _get_proxy_client() -> _ProxyClient | None:
    global _proxy_singleton
    rfd_str = os.environ.get('TACET_PROXY_RFD')
    wfd_str = os.environ.get('TACET_PROXY_WFD')
    if not rfd_str or not wfd_str:
        return None
    with _proxy_init_lock:
        if _proxy_singleton is None:
            rfd, wfd = int(rfd_str), int(wfd_str)
            if rfd < 3 or wfd < 3 or rfd == wfd:
                raise ResourceError('RESOURCE_CAPABILITY_INVALID')
            _proxy_singleton = _ProxyClient(rfd, wfd)
        return _proxy_singleton


class _ProxyFile:
    """File-like object backed by the host ResourceProxy (zero paths)."""

    def __init__(self, client: _ProxyClient, handle: int, writable: bool):
        self._client = client
        self._handle = handle
        self._writable = writable
        self._pos = 0
        self._closed = False
        if not writable:
            # Verify the handle is valid and readable up front (mirrors os.fdopen).
            self._client.size(handle)

    @property
    def closed(self):
        return self._closed

    def readable(self):
        return not self._closed and not self._writable

    def writable(self):
        return not self._closed and self._writable

    def seekable(self):
        return not self._closed and not self._writable

    def tell(self):
        if self._closed:
            raise ResourceError('RESOURCE_CLOSED')
        return self._pos

    def seek(self, offset: int, whence: int = io.SEEK_SET):
        if self._closed or self._writable:
            raise ResourceError('RESOURCE_CLOSED' if self._closed else 'RESOURCE_CAPABILITY_INVALID')
        if whence == io.SEEK_SET:
            target = offset
        elif whence == io.SEEK_CUR:
            target = self._pos + offset
        elif whence == io.SEEK_END:
            target = self._client.size(self._handle) + offset
        else:
            raise ResourceError('RESOURCE_INVALID')
        if target < 0:
            raise ResourceError('RESOURCE_INVALID')
        self._pos = target
        return target

    def read(self, size: int = -1) -> bytes:
        if self._closed or self._writable:
            raise ResourceError('RESOURCE_CLOSED' if self._closed else 'RESOURCE_CAPABILITY_INVALID')
        if size == 0:
            return b''
        if size < 0:
            out = bytearray()
            while True:
                chunk = self._client.pread(self._handle, self._pos, _PROXY_MAX_CHUNK)
                if not chunk:
                    break
                self._pos += len(chunk)
                out.extend(chunk)
            return bytes(out)
        out = bytearray()
        rem = size
        while rem > 0:
            chunk = self._client.pread(self._handle, self._pos, min(rem, _PROXY_MAX_CHUNK))
            if not chunk:
                break
            self._pos += len(chunk)
            out.extend(chunk)
            rem -= len(chunk)
        return bytes(out)

    def readinto(self, buffer):
        data = self.read(len(buffer))
        buffer[:len(data)] = data
        return len(data)

    def write(self, data):
        if self._closed or not self._writable:
            raise ResourceError('RESOURCE_CLOSED' if self._closed else 'RESOURCE_CAPABILITY_INVALID')
        return self._client.append(self._handle, data)

    def flush(self):
        if self._closed:
            raise ResourceError('RESOURCE_CLOSED')

    def close(self):
        self._closed = True


@contextmanager
def inherited_reader(reference: dict):
    """Open only a host-issued inherited or host-proxied descriptor; never interpret a path.

    Schema and attempt admission are required before this boundary. When the host
    launches a pooled worker with TACET_PROXY_RFD/WFD, I/O is transparently routed
    through the host resource proxy pipe so one worker can serve multiple tasks.
    """
    descriptor = reference.get('handle')
    if type(descriptor) is not int or descriptor < 3 or reference.get('mode') != 'read':
        raise ResourceError('RESOURCE_CAPABILITY_INVALID')
    owned = None
    try:
        proxy = _get_proxy_client()
        if proxy is not None:
            owned = _ProxyFile(proxy, descriptor, writable=False)
        else:
            owned = os.fdopen(os.dup(descriptor), 'rb')
        encryption = reference.get('encryption')
        if encryption:
            key = bytes.fromhex(encryption['key_hex'])
            source = ResourceReader(owned, key, encryption['resource_id'])
        else:
            source = owned
        try:
            yield source
        finally:
            if source is not owned:
                source.close()
    except ResourceError:
        raise
    except (OSError, KeyError, ValueError):
        raise ResourceError('RESOURCE_CAPABILITY_INVALID') from None
    finally:
        if owned is not None:
            owned.close()


@contextmanager
def inherited_writer(reference: dict, limit: int):
    """Open a host-issued inherited or host-proxied append-only descriptor as an encrypted writer.

    The host opens the descriptor with O_APPEND; the segment writer only appends
    ciphertext. A plaintext (unencrypted) write capability is refused.
    """
    descriptor = reference.get('handle')
    encryption = reference.get('encryption')
    if type(descriptor) is not int or descriptor < 3 or reference.get('mode') != 'write' or not encryption:
        raise ResourceError('RESOURCE_CAPABILITY_INVALID')
    owned = None
    try:
        proxy = _get_proxy_client()
        if proxy is not None:
            owned = _ProxyFile(proxy, descriptor, writable=True)
        else:
            owned = os.fdopen(os.dup(descriptor), 'ab')
        writer = ResourceWriter(owned, bytes.fromhex(encryption['key_hex']), encryption['resource_id'], limit)
        yield writer
        writer.close()
    except ResourceError:
        raise
    except (OSError, KeyError, ValueError):
        raise ResourceError('RESOURCE_CAPABILITY_INVALID') from None
    finally:
        if owned is not None:
            owned.close()


class ResourceReader:
    def __init__(self, source: BinaryIO, key: bytes, resource_id: str):
        self._source = source
        self._closed = False
        self._position = 0
        source.seek(0, io.SEEK_END)
        size = source.tell()
        if size < HEADER_BYTES + 16 or not resource_id or len(resource_id.encode()) > 1024:
            raise ResourceError('RESOURCE_INVALID')
        source.seek(0)
        self.header = _read(source, HEADER_BYTES)
        if self.header[:8] != MAGIC:
            raise ResourceError('RESOURCE_INVALID')
        if struct.unpack('>H', self.header[8:10])[0] != VERSION:
            raise ResourceError('RESOURCE_VERSION_UNSUPPORTED')
        if self.header[42:] != hashlib.sha256(resource_id.encode()).digest():
            raise ResourceError('RESOURCE_INVALID')
        self._cipher = _cipher(key, self.header[10:42])
        body = size - HEADER_BYTES
        self._segments = (body - 1) // RECORD_BYTES + 1
        self._last = body - (self._segments - 1) * RECORD_BYTES
        if not 16 <= self._last <= RECORD_BYTES:
            raise ResourceError('RESOURCE_INVALID')
        self.size = (self._segments - 1) * SEGMENT_BYTES + self._last - 16
        self._segment(self._segments - 1)

    def _segment(self, sequence):
        if self._closed:
            raise ResourceError('RESOURCE_CLOSED')
        final = sequence == self._segments - 1
        count = self._last if final else RECORD_BYTES
        self._source.seek(HEADER_BYTES + sequence * RECORD_BYTES)
        encrypted = _read(self._source, count)
        try:
            return self._cipher.decrypt(_nonce(sequence, final), encrypted,
                                        _aad(self.header, sequence, final))
        except InvalidTag:
            raise ResourceError('RESOURCE_INVALID') from None

    def read(self, size=-1):
        # Enforce bounded reads at the SDK boundary. Parser requests for the
        # whole stream must use explicit chunking rather than materialize it.
        if self._closed:
            raise ResourceError('RESOURCE_CLOSED')
        if not 0 <= size <= 1024 * 1024:
            raise ResourceError('RESOURCE_READ_LIMIT')
        left = min(size, max(0, self.size - self._position))
        output = bytearray()
        while left:
            sequence, offset = divmod(self._position, SEGMENT_BYTES)
            segment = self._segment(sequence)
            used = min(left, len(segment) - offset)
            output.extend(segment[offset:offset+used])
            self._position += used
            left -= used
        return bytes(output)

    def readinto(self, buffer):
        data = self.read(len(buffer))
        buffer[:len(data)] = data
        return len(data)

    def seek(self, offset, whence=io.SEEK_SET):
        if self._closed:
            raise ResourceError('RESOURCE_CLOSED')
        if whence == io.SEEK_CUR:
            offset += self._position
        elif whence == io.SEEK_END:
            offset += self.size
        elif whence != io.SEEK_SET:
            raise ResourceError('RESOURCE_INVALID')
        if offset < 0:
            raise ResourceError('RESOURCE_INVALID')
        self._position = offset
        return offset

    @property
    def closed(self):
        # libraries such as olefile probe this on the file object they are given
        return self._closed

    def readable(self):
        return not self._closed

    def writable(self):
        return False

    def seekable(self):
        return not self._closed

    def tell(self):
        if self._closed:
            raise ResourceError('RESOURCE_CLOSED')
        return self._position

    def verify(self):
        for sequence in range(self._segments):
            self._segment(sequence)

    def close(self):
        self._closed = True
        self._cipher = None
        # Python immutable bytes and backend cipher memory cannot be reliably
        # zeroed. Drop references; process lifecycle provides the outer bound.
        self.header = b''
