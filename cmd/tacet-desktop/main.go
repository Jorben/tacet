// Command tacet-desktop is the Tacet desktop application (MyGo WebView).
package main

import (
	"context"
	_ "embed"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	goruntime "runtime"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/protocol"

	"github.com/jorben/tacet/frontend"
	"github.com/jorben/tacet/internal/app"
	"github.com/jorben/tacet/internal/gui"
)

// The transparent black mask is a macOS template; Windows uses black or white
// ink to contrast with the taskbar. Both PNGs share the same alpha channel.
//
//go:embed assets/tray-template.png
var trayTemplate []byte

//go:embed assets/tray-dark.png
var trayDark []byte

//go:embed assets/tray-active-template.png
var trayActiveTemplate []byte

//go:embed assets/tray-active-dark.png
var trayActiveDark []byte

func main() {
	assets, err := fs.Sub(frontend.Dist, "dist")
	if err != nil {
		log.Fatal(err)
	}

	// One GUI instance per OS user and build mode (architecture 6.2).
	// Development and production use separate names/identifiers so their
	// single-instance locks never collide.
	mygo.App.SetName(appName)
	mygo.App.SetVersion(app.Version)
	if !mygo.App.RequestSingleInstanceLock() {
		return
	}

	host := &gui.MyGoHost{}
	// The engine opens on first use, so a busy workspace or an unavailable key
	// store is reported inside the window instead of ending the program.
	svc := gui.NewService(func(ctx context.Context) (app.Core, error) {
		ws, err := app.DefaultWorkspace("desktop")
		if err != nil {
			return nil, err
		}
		// For verification runs only: a separate workspace, and with it a separate credential entry
		// (the entry's account names the workspace), so a test never touches the person's own.
		if dir := os.Getenv("TACET_DESKTOP_WORKSPACE"); dir != "" && filepath.IsAbs(dir) {
			ws = dir
		}
		return app.OpenWith(ctx, app.Config{Workspace: ws, ProbeDevices: true})
	}, host)

	// Bind before Run so MYGO_GENERATE emits the TypeScript client and exits cleanly.
	mygo.Bind(svc)
	if err := protocol.Handle("mygo", gui.AssetHandler(svc, protocol.FileServer(assets))); err != nil {
		log.Fatal(err)
	}

	var (
		win           *mygo.Window
		trayAnimation *gui.TrayAnimation
	)

	// The window can be hidden to the tray with work going on; quitting is the tray's
	// or the window's explicit choice (architecture 6.2).
	mygo.App.OnWindowAllClosed(func() {})

	// OS logout, restart, or shutdown on both macOS and Windows (WM_ENDSESSION):
	// mark the exit to take the short order before OnQuit runs.
	mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
		if e.SessionEnding {
			gui.SystemEnding(svc)
		}
	})
	mygo.App.OnQuit(func() {
		if trayAnimation != nil {
			trayAnimation.Close()
		}
		_ = gui.Shutdown(svc)
	})

	showMainWindow := func() {
		if win == nil {
			return
		}
		win.Show()
		win.Restore()
		win.Focus()
	}

	mygo.App.OnSecondInstance(func([]string, string) { showMainWindow() })
	mygo.App.OnActivate(func(hasVisibleWindows bool) {
		if !hasVisibleWindows {
			showMainWindow()
		}
	})

	// Woken from sleep (NSWorkspaceDidWakeNotification / PBT_APMRESUMEAUTOMATIC): read the state again.
	mygo.Power.OnResume(func() { go gui.Woke(svc) })

	mygo.App.WhenReady(func() {
		win = mygo.NewWindow(windowOptions())
		host.Bind(win)
		gui.InterceptClose(win, svc)

		// The tray: what runs and what waits, "打开" and "退出" (architecture 6.2).
		status := &mygo.MenuItem{Label: "没有进行中的任务", Disabled: true}
		menu := mygo.NewMenu([]*mygo.MenuItem{
			status,
			mygo.Separator(),
			{Label: "打开 Tacet", Click: func(*mygo.MenuItem, *mygo.Window) { showMainWindow() }},
			{Label: "退出", Click: func(*mygo.MenuItem, *mygo.Window) {
				showMainWindow()
				gui.RequestQuit(svc)
			}},
		})
		tray, err := mygo.NewTray(mygo.TrayOptions{
			ID:             "tacet",
			Icon:           trayTemplate,
			IconIsTemplate: goruntime.GOOS == "darwin",
			ToolTip:        app.Name,
			Menu:           menu,
		})
		if err != nil {
			log.Printf("tacet-desktop: tray unavailable: %v", err)
			return
		}
		var curFrame int
		showTrayFrame := func(frame int) {
			curFrame = frame
			light, dark := trayTemplate, trayDark
			if frame == 1 {
				light, dark = trayActiveTemplate, trayActiveDark
			}
			if goruntime.GOOS == "darwin" {
				_ = tray.SetIcon(light, true)
			} else if tray.Dark() {
				_ = tray.SetIcon(dark, false)
			} else {
				_ = tray.SetIcon(light, false)
			}
		}
		showTrayFrame(0)
		if goruntime.GOOS != "darwin" {
			tray.OnAppearanceChange(func() { showTrayFrame(curFrame) })
		}
		trayAnimation = gui.NewTrayAnimation(func(fn func()) { go mygo.RunOnMain(fn) }, showTrayFrame)
		tray.OnClick(showMainWindow)
		host.BindTray(tray, status, trayAnimation)
	})

	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}

// windowOptions is the main window. On macOS the frontend draws the title bar and marks it
// draggable (--app-region: drag) under the native traffic lights, so the two must agree on height.
// Windows keeps its native OS title bar (host.css has no right-side caption-button inset).
func windowOptions() mygo.WindowOptions {
	return windowOptionsFor(goruntime.GOOS)
}

func windowOptionsFor(goos string) mygo.WindowOptions {
	opts := mygo.WindowOptions{
		Title:           app.Name,
		Width:           1180,
		Height:          760,
		MinWidth:        960,
		MinHeight:       600,
		BackgroundColor: "#fafaf8",
		URL:             "/",
	}
	if goos == "darwin" {
		opts.TitleBarStyle = mygo.TitleBarHiddenInset
		opts.TitleBarHeight = 40
	}
	return opts
}
