//go:build darwin

package platform

import (
	"testing"
	"time"
)

func TestTheSystemEndingNotificationReachesTheHandler(t *testing.T) {
	ending.mu.Lock()
	prev := append([]func(){}, ending.fn...)
	ending.fn = nil
	ending.mu.Unlock()
	t.Cleanup(func() {
		ending.mu.Lock()
		ending.fn = prev
		ending.mu.Unlock()
	})

	got := make(chan struct{}, 4)
	OnSystemEnding(func() { got <- struct{}{} })
	postSystemEndingForTest()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the power-off notification was not delivered")
	}
}

func TestMultipleSystemEndingHandlersEachFireOnce(t *testing.T) {
	ending.mu.Lock()
	prev := append([]func(){}, ending.fn...)
	ending.fn = nil
	ending.mu.Unlock()
	t.Cleanup(func() {
		ending.mu.Lock()
		ending.fn = prev
		ending.mu.Unlock()
	})

	first := make(chan struct{}, 4)
	second := make(chan struct{}, 4)
	OnSystemEnding(func() { first <- struct{}{} })
	OnSystemEnding(func() { second <- struct{}{} })

	postSystemEndingForTest()

	for name, ch := range map[string]chan struct{}{"first": first, "second": second} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s handler was not called", name)
		}
		select {
		case <-ch:
			t.Fatalf("%s handler was called more than once (duplicate observer)", name)
		default:
		}
	}
}
