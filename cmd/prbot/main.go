// Command prbot is a self-hosted pull request review bot driven by a local
// or hosted LLM (LM Studio / Ollama), managed through a small web UI.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/bot"
	"github.com/OMG-Software/omg-review-bot/internal/store"
	"github.com/OMG-Software/omg-review-bot/internal/version"
	"github.com/OMG-Software/omg-review-bot/internal/web"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	listen := flag.String("listen", env("PRBOT_LISTEN", "127.0.0.1:8080"), "address for the web UI (use 0.0.0.0:8080 to allow other machines)")
	data := flag.String("data", env("PRBOT_DATA", "data"), "data directory for the database and skill")
	hosts := flag.String("hosts", env("PRBOT_HOSTS", ""), "further host names the web UI may be opened under, separated by commas (IP addresses, localhost and the Public URL always work)")
	resetPw := flag.Bool("reset-password", false, "clear the admin password (set a new one in the web UI), then exit")
	showVersion := flag.Bool("version", false, "print the version, then exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("prbot", version.String())
		return
	}

	if err := run(*listen, *data, *hosts, *resetPw); err != nil {
		fmt.Fprintln(os.Stderr, "prbot:", err)
		os.Exit(1)
	}
}

func run(listen, dataDir, hosts string, resetPw bool) error {
	service := isService()
	if !filepath.IsAbs(dataDir) && service {
		// Services start in a system directory; keep data next to the binary.
		if exe, err := os.Executable(); err == nil {
			dataDir = filepath.Join(filepath.Dir(exe), dataDir)
		}
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	warning, err := makePrivate(dataDir)
	if err != nil {
		return err
	}

	var out io.Writer = os.Stderr
	if service {
		f, err := os.OpenFile(filepath.Join(dataDir, "prbot.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		out = f
	}
	logger := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if warning != "" {
		logger.Warn(warning)
	}

	st, err := store.Open(filepath.Join(dataDir, dbFile))
	if err != nil {
		return err
	}
	defer st.Close()

	if resetPw {
		if err := st.Delete("admin_password"); err != nil {
			return err
		}
		fmt.Println("Admin password cleared. Start prbot and open the web UI to set a new one; doing so signs everyone out.")
		return nil
	}

	// Before anything is changed: a second copy started by mistake stops here.
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	defer ln.Close()

	logger.Info("starting prbot", "version", version.String())
	b := bot.New(st, dataDir, logger)
	srv, err := web.New(st, b, logger)
	if err != nil {
		return err
	}

	if err := srv.AllowHosts(hosts); err != nil {
		return errors.Join(fmt.Errorf("-hosts: %w", err), srv.Close())
	}

	return runPlatform(func(ctx context.Context) error {
		go b.Run(ctx)
		limit := newConnLimiter(ln, maxConns)
		// There's no WriteTimeout, as testing a model can take an hour: the
		// web server sets a deadline for each answer. It does the same for
		// each form, so ReadTimeout only has to allow the largest upload, a
		// 25 MB skill, on a slow link.
		hs := &http.Server{Handler: srv, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 10 * time.Minute,
			IdleTimeout: 2 * time.Minute, ConnState: limit.connState}
		errc := make(chan error, 1)
		go func() {
			logger.Info("web UI listening", "url", "http://"+listen, "data", dataDir)
			errc <- hs.Serve(limit)
		}()
		select {
		case <-ctx.Done():
			logger.Info("shutting down")
			defer b.Shutdown(5 * time.Second) // before the store closes
			return shutDown(hs, srv, shutdownWait, logger)
		case err := <-errc:
			_ = hs.Close()
			return errors.Join(err, srv.Close())
		}
	})
}

// maxConns is how many connections to the web UI are open at once. It leaves
// most of even a low limit on open files to the database, git and the calls
// to GitHub and the models.
const maxConns = 512

// shutdownWait is how long requests under way have to finish at a stop.
const shutdownWait = 10 * time.Second

// shutDown stops hs, cutting off requests that take longer than wait, and
// then closes srv, which records a clean stop. A client that never finishes
// its request can't keep that from happening.
func shutDown(hs *http.Server, srv io.Closer, wait time.Duration, logger *slog.Logger) error {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if err := hs.Shutdown(ctx); err != nil {
		logger.Warn("closing the connections of requests that didn't finish", "err", err)
		_ = hs.Close()
	}
	return srv.Close()
}
