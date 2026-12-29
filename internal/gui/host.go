package gui

import (
	"errors"
	"io"
	"os"
	"sync"
	"unicode/utf8"

	"github.com/egoist/mygo"

	"github.com/jorben/tacet/internal/app"
)

// Typed MyGo events declared at package level so `mygo generate` / MYGO_GENERATE
// emits their TypeScript subscriptions into frontend/src/mygo.ts.
var (
	BatchChangedEvent   = mygo.NewEvent[app.BatchStatus](EventBatchChanged)
	FilesDroppedEvent   = mygo.NewEvent[[]string](EventFilesDropped)
	CloseRequestedEvent = mygo.NewEvent[struct{}](EventCloseRequested)
	QuitRequestedEvent  = mygo.NewEvent[struct{}](EventQuitRequested)
)

// MyGoHost is the Host over a running MyGo application. It is created before
// the window exists and bound once the window is up.
type MyGoHost struct {
	mu  sync.Mutex
	win *mygo.Window

	tray          *mygo.Tray
	trayStatus    *mygo.MenuItem
	trayAnimation *TrayAnimation
	trayLabel     string
}

// Bind connects the host to the running window and forwards files dropped
// on the window (which carry real paths, unlike a browser drop) as an event.
func (h *MyGoHost) Bind(win *mygo.Window) {
	h.mu.Lock()
	h.win = win
	h.mu.Unlock()
	win.OnFileDrop(func(e *mygo.FileDropEvent) {
		if len(e.Paths) > 0 {
			h.Emit(EventFilesDropped, e.Paths)
		}
	})
}

func (h *MyGoHost) bound() (*mygo.Window, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.win == nil {
		return nil, errors.New("HOST_UNAVAILABLE")
	}
	return h.win, nil
}

func (h *MyGoHost) PickFiles(title string) ([]string, error) {
	win, err := h.bound()
	if err != nil {
		return nil, err
	}
	files, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:   win,
		Title:    title,
		Multiple: true,
		Filters: []mygo.FileFilter{{
			Name:       "文档",
			Extensions: []string{"pdf", "docx", "txt", "md", "log", "csv", "json", "jsonl", "xlsx"},
		}},
	})
	if err != nil {
		return nil, errors.New("DIALOG_FAILED")
	}
	return files, nil
}

func (h *MyGoHost) PickFolder(title string) (string, error) {
	win, err := h.bound()
	if err != nil {
		return "", err
	}
	dirs, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:            win,
		Title:             title,
		Directory:         true,
		CreateDirectories: true,
	})
	if err != nil {
		return "", errors.New("DIALOG_FAILED")
	}
	if len(dirs) == 0 {
		return "", nil
	}
	return dirs[0], nil
}

func (h *MyGoHost) OpenDirectory(path string) error {
	if _, err := h.bound(); err != nil {
		return err
	}
	if err := mygo.Shell.OpenPath(path); err != nil {
		return errors.New("OPEN_DIRECTORY_FAILED")
	}
	return nil
}

func (h *MyGoHost) SaveText(title, suggested, text string) (bool, error) {
	win, err := h.bound()
	if err != nil {
		return false, err
	}
	path, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
		Parent:            win,
		Title:             title,
		DefaultPath:       suggested,
		CreateDirectories: true,
		Filters:           []mygo.FileFilter{{Name: "Tacet 配置", Extensions: []string{"json"}}},
	})
	if err != nil {
		return false, errors.New("DIALOG_FAILED")
	}
	if path == "" {
		return false, nil
	}
	// a file the person names is never overwritten silently by this call: the dialog asks for that itself
	if err = os.WriteFile(path, []byte(text), 0o600); err != nil {
		return false, errors.New("WRITE_FAILED")
	}
	return true, nil
}

func (h *MyGoHost) PickText(title string, limit int64) (string, bool, error) {
	win, err := h.bound()
	if err != nil {
		return "", false, err
	}
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent:  win,
		Title:   title,
		Filters: []mygo.FileFilter{{Name: "Tacet 配置", Extensions: []string{"json"}}},
	})
	if err != nil {
		return "", false, errors.New("DIALOG_FAILED")
	}
	if len(paths) == 0 || paths[0] == "" {
		return "", false, nil
	}
	f, err := os.Open(paths[0])
	if err != nil {
		return "", false, errors.New("READ_FAILED")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit || !utf8.Valid(data) {
		return "", false, errors.New("FILE_INVALID")
	}
	return string(data), true, nil
}

func (h *MyGoHost) HideWindow() error {
	win, err := h.bound()
	if err != nil {
		return err
	}
	win.Hide()
	return nil
}

func (h *MyGoHost) QuitApp() error {
	if _, err := h.bound(); err != nil {
		return err
	}
	mygo.App.Quit()
	return nil
}

func (h *MyGoHost) OpenURL(rawURL string) error {
	if _, err := h.bound(); err != nil {
		return err
	}
	if err := mygo.Shell.OpenExternal(rawURL); err != nil {
		return errors.New("OPEN_URL_FAILED")
	}
	return nil
}

func (h *MyGoHost) Emit(event string, data any) {
	win, err := h.bound()
	if err != nil {
		return
	}
	switch event {
	case EventBatchChanged:
		if st, ok := data.(app.BatchStatus); ok {
			_ = BatchChangedEvent.Emit(win, st)
		}
	case EventFilesDropped:
		if files, ok := data.([]string); ok {
			_ = FilesDroppedEvent.Emit(win, files)
		}
	case EventCloseRequested:
		_ = CloseRequestedEvent.Emit(win, struct{}{})
	case EventQuitRequested:
		_ = QuitRequestedEvent.Emit(win, struct{}{})
	}
}

// BindTray connects the tray: its status line and its tooltip show the activity.
func (h *MyGoHost) BindTray(tray *mygo.Tray, status *mygo.MenuItem, animation *TrayAnimation) {
	h.mu.Lock()
	h.tray, h.trayStatus, h.trayAnimation = tray, status, animation
	h.mu.Unlock()
}

// ShowActivity is TrayHost: it updates the tray from any goroutine.
func (h *MyGoHost) ShowActivity(a Activity) {
	h.mu.Lock()
	tray, status, animation := h.tray, h.trayStatus, h.trayAnimation
	h.trayLabel = a.Label()
	h.mu.Unlock()
	if tray == nil {
		return
	}
	if animation != nil {
		animation.SetRunning(a.Running > 0)
	}
	go mygo.RunOnMain(func() {
		h.mu.Lock()
		label := h.trayLabel
		h.mu.Unlock()
		if status != nil {
			status.SetLabel(label)
		}
		tray.SetToolTip("Tacet · " + label)
	})
}
