package web

import (
	"embed"
	"io/fs"
)

//go:embed all:desktop all:mobile
var assets embed.FS

// DesktopFS returns the embedded filesystem for the Wails desktop window UI.
func DesktopFS() fs.FS {
	sub, err := fs.Sub(assets, "desktop")
	if err != nil {
		return assets
	}
	return sub
}

// MobileFS returns the embedded filesystem for the HarmonyOS browser PWA UI.
func MobileFS() fs.FS {
	sub, err := fs.Sub(assets, "mobile")
	if err != nil {
		return assets
	}
	return sub
}

// TrayIconPNG returns the embedded PNG icon bytes for the Windows system tray.
func TrayIconPNG() []byte {
	data, err := assets.ReadFile("mobile/icon-192.png")
	if err != nil {
		return nil
	}
	return data
}
