package main

import (
	"log"
	"net/http"
	"os"

	"github.com/aliyun/fc-runtime-go-sdk/fc"

	"github.com/cloudcarver/ossir/internal/app"
	"github.com/cloudcarver/ossir/internal/registry"
)

func main() {
	cfg, err := app.LoadConfigFromEnv()
	if err != nil {
		log.Fatal(err)
	}

	handler, err := app.NewRegistryHandler(cfg)
	if err != nil {
		log.Fatal(err)
	}

	switch os.Getenv("OSSIR_FC_MODE") {
	case "runtime-api":
		fc.StartHttp(registry.HandleFCHTTP(handler))
		return
	case "http-server":
	default:
		if os.Getenv("FC_RUNTIME_API") != "" {
			fc.StartHttp(registry.HandleFCHTTP(handler))
			return
		}
	}

	log.Printf("listening on %s", cfg.ListenAddr)
	log.Fatal(http.ListenAndServe(cfg.ListenAddr, handler))
}
