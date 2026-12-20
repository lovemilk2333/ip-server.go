package ipserver

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/alexflint/go-arg"
)

var args struct {
	ConfigPath string `arg:"-c,env" default:"config.yaml"`
}

func Init(config *Config) error {
	if err := LoadGeo(config.Database.GeoPath); err != nil {
		return err
	}

	if err := LoadGeoIP(config.Database.GeoIPPath); err != nil {
		return err
	}

	return nil
}

func Close() {
	if err := CloseGeo(); err != nil {
		logger.Warn("cannot close geo db", "err", err)
	}

	if err := CloseGeoIP(); err != nil {
		logger.Warn("cannot close geoip db", "err", err)
	}
}

func fatal(msg string, args ...any) {
	logger.Error(msg, args...)
	os.Exit(1)
}

func Main() {
	arg.MustParse(&args)

	configData, err := os.ReadFile(args.ConfigPath)
	if err != nil {
		fatal("read config", "err", err)
	}

	config, err := ParseConfig(configData)
	if err != nil {
		fatal("load config", "err", err)
	}

	config.ApplyLog()

	logger.Info("config loaded", "path", args.ConfigPath)

	if err := Init(config); err != nil {
		fatal("init", "err", err)
	}

	defer Close()
	handler, err := NewHTTPHandler(config)
	if err != nil {
		fatal("configure HTTP server", "err", err)
	}
	reloadable := NewReloadableHandler(handler)
	server := &http.Server{Addr: config.Server.Listen, Handler: reloadable, ReadHeaderTimeout: 5 * time.Second}
	serverErr := make(chan error, 1)
	go func() {
		logger.Info("HTTP server listening", "addr", config.Server.Listen)
		serverErr <- server.ListenAndServe()
	}()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	for {
		select {
		case sig := <-signals:
			if sig == syscall.SIGHUP {
				logger.Info("configuration reload requested", "signal", sig.String())
				if next, err := reloadServerConfig(args.ConfigPath, config, reloadable); err != nil {
					logger.Error("configuration reload failed", "err", err)
				} else {
					config = next
					logger.Info("configuration reloaded", "path", args.ConfigPath)
				}
				continue
			}
			logger.Info("shutdown signal received", "signal", sig.String())
		case err := <-serverErr:
			if !errors.Is(err, http.ErrServerClosed) {
				logger.Error("HTTP server stopped", "err", err)
			}
			return
		}
		break
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		logger.Warn("graceful shutdown failed", "err", err)
		if closeErr := server.Close(); closeErr != nil {
			logger.Warn("force close HTTP server", "err", closeErr)
		}
	}
}

func reloadServerConfig(path string, current *Config, handler *ReloadableHandler) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	next, err := ParseConfig(data)
	if err != nil {
		return nil, err
	}
	if current != nil && next.Server.Listen != current.Server.Listen {
		return nil, errors.New("server.listen cannot be changed by config reload")
	}
	nextHandler, err := NewHTTPHandler(next)
	if err != nil {
		return nil, err
	}
	if err := LoadGeo(next.Database.GeoPath); err != nil {
		return nil, err
	}
	if err := LoadGeoIP(next.Database.GeoIPPath); err != nil {
		return nil, err
	}
	if err := next.ApplyLog(); err != nil {
		return nil, err
	}
	handler.Store(nextHandler)
	return next, nil
}
