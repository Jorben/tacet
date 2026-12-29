package main

import (
	"os"
	"regexp"
	"runtime/debug"
	"strconv"
	"testing"

	"github.com/egoist/mygo"
)

// webViewOverhang is how far the web view reaches above the top of the window: verified from MyGo
// source (internal/darwin/window.go) as 0px overhang, with macOS traffic lights centred vertically
// inside TitleBarHeight (at TitleBarHeight / 2); still requires real macOS screenshot measurement
// on the integrated binary.
const (
	webViewOverhang = 0
	overhangMyGo    = "v1.0.0-beta.18"
	titleBarBorder  = 1 // .titlebar border-bottom, shell.css
)

// The traffic lights sit on the middle line of the title bar the frontend draws for macOS: both the
// visible bar above its border and the content laid out inside it.
func TestTheTrafficLightsSitOnTheMiddleOfTheTitleBar(t *testing.T) {
	opts := windowOptionsFor("darwin")
	if opts.TitleBarStyle != mygo.TitleBarHiddenInset {
		t.Fatalf("the macOS window is no longer hidden-inset (the page draws the title bar): %q", opts.TitleBarStyle)
	}
	if opts.TitleBarHeight <= 0 || opts.TitleBarHeight%2 != 0 {
		t.Fatalf("TitleBarHeight must be a positive even pixel count so traffic lights centre cleanly: %d", opts.TitleBarHeight)
	}
	if v := mygoVersion(t); v != overhangMyGo {
		t.Fatalf("MyGo is %s; the web view overhang (%dpx) was verified on %s: verify it again", v, webViewOverhang, overhangMyGo)
	}

	centre := opts.TitleBarHeight / 2
	height, padTop := titleBar(t)
	// In window coordinates the bar runs from -overhang to height-overhang, its border last.
	if visible := height - webViewOverhang - titleBarBorder; visible != 2*centre {
		t.Errorf("traffic lights are centred %dpx from the top (TitleBarHeight %d) but the bar above the border is %dpx: middle at %gpx",
			centre, opts.TitleBarHeight, visible, float64(visible)/2)
	}
	if mid := float64(padTop+height-titleBarBorder)/2 - webViewOverhang; mid != float64(centre) {
		t.Errorf("traffic lights are centred %dpx from the top but the title bar centres its content %gpx from the top", centre, mid)
	}
}

// Windows keeps its native OS title bar because host.css reserves no right-side inset for
// Windows caption buttons; TitleBarHiddenInset must stay darwin-only.
func TestWindowsKeepsTheNativeTitleBar(t *testing.T) {
	opts := windowOptionsFor("windows")
	if opts.TitleBarStyle != "" || opts.TitleBarHeight != 0 {
		t.Fatalf("Windows must keep the default native title bar, got TitleBarStyle=%q TitleBarHeight=%d",
			opts.TitleBarStyle, opts.TitleBarHeight)
	}
}

func mygoVersion(t *testing.T) string {
	t.Helper()
	info, ok := debug.ReadBuildInfo()
	if !ok {
		t.Fatal("no build info")
	}
	for _, d := range info.Deps {
		if d.Path == "github.com/egoist/mygo" {
			if d.Replace != nil {
				return d.Replace.Version
			}
			return d.Version
		}
	}
	t.Fatal("MyGo is not a dependency")
	return ""
}

// titleBar is the macOS title bar row and its top padding: the darwin overrides in host.css, or
// else the browser prototype's in shell.css.
func titleBar(t *testing.T) (height, padTop int) {
	t.Helper()
	read := func(path string) []byte {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	px := func(re string, css []byte) (int, bool) {
		m := regexp.MustCompile(re).FindSubmatch(css)
		if m == nil {
			return 0, false
		}
		n, _ := strconv.Atoi(string(m[1]))
		return n, true
	}
	host, shell := read("../../frontend/src/styles/host.css"), read("../../frontend/src/styles/shell.css")
	height, ok := px(`:root\[data-host="darwin"\] \.win \{[^}]*grid-template-rows:\s*(\d+)px`, host)
	if !ok {
		if height, ok = px(`(?m)^\.win\{[^}]*grid-template-rows:(\d+)px`, shell); !ok {
			t.Fatal("no title bar height in host.css or shell.css")
		}
	}
	padTop, _ = px(`:root\[data-host="darwin"\] \.titlebar \{[^}]*padding-top:\s*(\d+)px`, host)
	return height, padTop
}
