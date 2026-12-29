//go:build !darwin

package platform

// OnSystemEnding is not observed here: on Windows the desktop entry receives
// WM_QUERYENDSESSION and WM_ENDSESSION through MyGo's App.OnBeforeQuit
// (QuitEvent.SessionEnding).
func OnSystemEnding(func()) {}
