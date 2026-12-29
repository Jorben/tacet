package gui

import "github.com/egoist/mygo"

// EventCloseRequested is emitted to the frontend when the user asks to close
// the main window. The frontend decides what happens next (minimise, confirm
// unfinished tasks, quit); it must keep in sync with src/services/mygo.ts.
const EventCloseRequested = "tacet:close-requested"

// EmitCloseRequested tells the frontend that the user asked to close win.
func EmitCloseRequested(win *mygo.Window) {
	if win == nil {
		return
	}
	_ = CloseRequestedEvent.Emit(win, struct{}{})
}

// RequestQuit is the tray's "退出": once the window handles closes it decides (and asks when work is
// unfinished); before that, nothing of the person's can be lost and the application quits.
func RequestQuit(svc *Service) {
	if svc.closeReady.Load() && svc.host != nil {
		svc.host.Emit(EventQuitRequested, nil)
		return
	}
	if svc.host != nil && svc.host.QuitApp() == nil {
		return
	}
	mygo.App.Quit()
}

// InterceptClose hands user-initiated closes of win to the frontend once it has
// announced itself with Service.CloseHandlerReady. The close is prevented here;
// the frontend hides or quits through Service when it is done. When Quitting is
// true (App.Quit, Cmd+Q, SIGINT/SIGTERM, or OS session ending), the close is
// allowed through so shutdown is never blocked.
func InterceptClose(win *mygo.Window, svc *Service) {
	win.OnClose(func(e *mygo.CloseEvent) {
		if e.Quitting || !svc.closeReady.Load() {
			return
		}
		e.PreventDefault()
		EmitCloseRequested(win)
	})
}
