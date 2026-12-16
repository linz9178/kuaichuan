package main

import (
	"log"
	"os"
	"strings"

	"github.com/linz9178/kuaichuan/internal/config"
	"github.com/linz9178/kuaichuan/internal/desktop"
	"github.com/linz9178/kuaichuan/web"
	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
)

func main() {
	startHidden := false
	var initialPaths []string
	for _, arg := range os.Args[1:] {
		trimmed := strings.TrimSpace(arg)
		if trimmed == "" {
			continue
		}
		if trimmed == "--tray" || trimmed == "--hidden" {
			startHidden = true
			continue
		}
		if strings.HasPrefix(trimmed, "-") {
			continue
		}
		if _, err := os.Stat(trimmed); err == nil {
			initialPaths = append(initialPaths, trimmed)
		}
	}

	cfgPath, err := config.DefaultConfigPath()
	var cfg config.Config
	if err == nil {
		cfg, _ = config.Load(cfgPath)
	} else {
		cfg = config.Default()
	}

	app, err := desktop.NewApp(cfg, cfgPath, web.MobileFS(), web.FontsFS(), web.TrayIconPNG(), initialPaths)
	if err != nil {
		log.Fatalf("初始化 USB 快传失败: %v", err)
	}

	err = wails.Run(&options.App{
		Title:            "USB 快传 · Kuaichuan",
		Width:            1080,
		Height:           740,
		MinWidth:         840,
		MinHeight:        580,
		StartHidden:      startHidden,
		BackgroundColour: &options.RGBA{R: 250, G: 249, B: 245, A: 255},
		AssetServer: &assetserver.Options{
			Assets:  web.DesktopFS(),
			Handler: app.MediaHandler(),
		},
		DragAndDrop: &options.DragAndDrop{
			EnableFileDrop:     true,
			DisableWebViewDrop: false,
		},
		SingleInstanceLock: &options.SingleInstanceLock{
			UniqueId:               "com.linz9178.kuaichuan.usb.v1",
			OnSecondInstanceLaunch: app.OnSecondInstance,
		},
		Windows: &windows.Options{
			Theme: windows.Light,
			CustomTheme: &windows.ThemeSettings{
				LightModeTitleBar:          windows.RGB(250, 249, 245),
				LightModeTitleText:         windows.RGB(20, 20, 19),
				LightModeBorder:            windows.RGB(229, 226, 217),
				LightModeTitleBarInactive:  windows.RGB(244, 242, 235),
				LightModeTitleTextInactive: windows.RGB(135, 134, 127),
			},
		},
		OnStartup:     app.Startup,
		OnBeforeClose: app.BeforeClose,
		OnShutdown:    app.Shutdown,
		Bind: []interface{}{
			app,
		},
	})
	if err != nil {
		log.Fatalf("运行桌面窗口失败: %v", err)
	}
}
