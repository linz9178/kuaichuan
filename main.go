package main

import (
	"log"

	"github.com/linz9178/kuaichuan/internal/config"
	"github.com/linz9178/kuaichuan/internal/desktop"
	"github.com/linz9178/kuaichuan/web"
	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
)

func main() {
	cfgPath, err := config.DefaultConfigPath()
	var cfg config.Config
	if err == nil {
		cfg, _ = config.Load(cfgPath)
	} else {
		cfg = config.Default()
	}

	app, err := desktop.NewApp(cfg, cfgPath, web.MobileFS())
	if err != nil {
		log.Fatalf("初始化 USB 快传失败: %v", err)
	}

	err = wails.Run(&options.App{
		Title:     "USB 快传 · Kuaichuan",
		Width:     1080,
		Height:    740,
		MinWidth:  820,
		MinHeight: 580,
		AssetServer: &assetserver.Options{
			Assets:  web.DesktopFS(),
			Handler: app.MediaHandler(),
		},
		DragAndDrop: &options.DragAndDrop{
			EnableFileDrop:     true,
			DisableWebViewDrop: true,
		},
		OnStartup:  app.Startup,
		OnShutdown: app.Shutdown,
		Bind: []interface{}{
			app,
		},
	})
	if err != nil {
		log.Fatalf("运行桌面窗口失败: %v", err)
	}
}
