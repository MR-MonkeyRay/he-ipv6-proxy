// Command he-ipv6-proxy is a dependency-light IPv6 source-rotating forward proxy.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MR-MonkeyRay/he-ipv6-proxy/internal/config"
	"github.com/MR-MonkeyRay/he-ipv6-proxy/internal/dedup"
	"github.com/MR-MonkeyRay/he-ipv6-proxy/internal/logx"
	"github.com/MR-MonkeyRay/he-ipv6-proxy/internal/netx"
	"github.com/MR-MonkeyRay/he-ipv6-proxy/internal/proxy"
	"github.com/MR-MonkeyRay/he-ipv6-proxy/internal/sysenv"
)

const usage = `he-ipv6-proxy — IPv6 source-rotating forward proxy (plain HTTP + CONNECT)

usage:
  he-ipv6-proxy [run] [-c config.toml]       serve (default when no command is given)
  he-ipv6-proxy doctor [-c config.toml]      probe every prerequisite, print exact fixes
  he-ipv6-proxy env-setup [-c config.toml]   apply the guest-side AnyIP route (needs root)

flags:
  -c, --config path   TOML config file (default "config.toml")

exit codes:
  0 success   1 runtime failure   2 config error   3 prerequisite check failed
`

const (
	exitRuntime  = 1
	exitConfig   = 2
	exitSelfTest = 3

	shutdownGrace  = 30 * time.Second
	maxHeaderBytes = 32 << 10
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:]))
}

func run(ctx context.Context, args []string) int {
	cmd := "run"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}

	fs := flag.NewFlagSet("he-ipv6-proxy", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	cfgPath := fs.String("c", "config.toml", "path to the TOML config file")
	fs.StringVar(cfgPath, "config", "config.toml", "path to the TOML config file")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return exitConfig
	}

	switch cmd {
	case "run":
		return runServe(ctx, *cfgPath)
	case "doctor":
		return runDoctor(ctx, *cfgPath)
	case "env-setup":
		return runEnvSetup(ctx, *cfgPath)
	default:
		fmt.Fprintf(os.Stderr, "he-ipv6-proxy: unknown command %q\n\n%s", cmd, usage)
		return exitConfig
	}
}

func runServe(ctx context.Context, cfgPath string) int {
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return fail(exitConfig, err)
	}
	// A log destination that cannot be opened is not retryable: fail like a
	// config error so the unit's RestartPreventExitStatus=2 3 stops the loop.
	sink, err := logx.Open(cfg.Log)
	if err != nil {
		return fail(exitConfig, err)
	}
	defer sink.Close()
	log := sink.Logger()
	if path := sink.Path(); path != "" {
		log.Info("logging to file", "file", path)
		// logrotate moves the file and sends SIGHUP; without a log file the
		// default HUP behaviour (terminate) is left alone.
		hup := make(chan os.Signal, 1)
		hupDone := make(chan struct{})
		var hupWG sync.WaitGroup
		signal.Notify(hup, syscall.SIGHUP)
		hupWG.Add(1)
		go func() {
			defer hupWG.Done()
			for {
				select {
				case <-hupDone:
					return
				case <-hup:
					if err := sink.Reopen(); err != nil {
						log.Error("log reopen failed, keeping the current file", "err", err)
						continue
					}
					log.Info("log file reopened", "file", path)
				}
			}
		}()
		defer func() {
			signal.Stop(hup)
			close(hupDone)
			hupWG.Wait()
		}()
	}

	set := dedup.NewBounded(cfg.Dedup.TTL.Std(), cfg.Dedup.MaxEntries)
	rot := netx.New(cfg.Pool(), set, cfg.Network.DialTimeout.Std(), log)
	rot.SetBlockPrivate(cfg.Network.BlockPrivate)

	if cfg.Runtime.SelfCheck {
		ps := sysenv.Check(ctx, cfg, rot)
		if err := ps.Err(); err != nil {
			for _, p := range ps {
				fmt.Fprintln(os.Stderr, p.Line())
			}
			fmt.Fprintf(os.Stderr, "he-ipv6-proxy: prerequisite check failed; see `he-ipv6-proxy doctor -c %s`\n", cfgPath)
			return exitSelfTest
		}
		log.Debug("prerequisite check passed")
	}

	// Bind before serving so a port clash fails fast with a clear message.
	ln, err := net.Listen("tcp", cfg.Server.Listen)
	if err != nil {
		return fail(exitRuntime, fmt.Errorf("listen on %s: %w", cfg.Server.Listen, err))
	}

	sweepCtx, stopSweep := context.WithCancel(context.Background())
	defer stopSweep()
	go set.Run(sweepCtx, cfg.Dedup.SweepInterval.Std())

	px := proxy.New(cfg, rot.Dial, log)
	srv := &http.Server{
		Handler: px,
		// No upstream deadline: responses may be large and slow. Rotated
		// sources are only used for outbound dials, so a stalled client
		// cannot pin one.
		ReadTimeout:       0,
		WriteTimeout:      0,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout.Std(),
		IdleTimeout:       cfg.Network.IdleTimeout.Std(),
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelError),
	}

	log.Info("listening", "addr", ln.Addr().String(), "pool", cfg.Pool().String(),
		"auth", cfg.Auth.Enabled, "dedup_ttl", cfg.Dedup.TTL.Std().String())

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	select {
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fail(exitRuntime, fmt.Errorf("serve: %w", err))
		}
		return 0
	case <-ctx.Done():
	}

	log.Info("shutting down", "grace", shutdownGrace.String())
	shutCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	srvErr := srv.Shutdown(shutCtx)
	tunErr := px.Shutdown(shutCtx)
	if srvErr != nil || tunErr != nil {
		log.Error("graceful shutdown timed out, closing remaining connections", "srv_err", srvErr, "tunnel_err", tunErr)
		_ = srv.Close()
		return exitRuntime
	}
	return 0
}

func runDoctor(ctx context.Context, cfgPath string) int {
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return fail(exitConfig, err)
	}
	log := logx.Console(cfg.Log.Level)
	set := dedup.NewBounded(cfg.Dedup.TTL.Std(), cfg.Dedup.MaxEntries)
	rot := netx.New(cfg.Pool(), set, cfg.Network.DialTimeout.Std(), log)
	rot.SetBlockPrivate(cfg.Network.BlockPrivate)

	ps := sysenv.Doctor(ctx, cfg, rot)
	for _, p := range ps {
		fmt.Println(p.Line())
	}
	if ps.Failed() {
		return exitRuntime
	}
	return 0
}

func runEnvSetup(ctx context.Context, cfgPath string) int {
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return fail(exitConfig, err)
	}
	if err := sysenv.EnvSetup(ctx, cfg, logx.Console(cfg.Log.Level)); err != nil {
		return fail(exitRuntime, err)
	}
	return 0
}

func loadConfig(path string) (*config.Config, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func fail(code int, err error) int {
	fmt.Fprintf(os.Stderr, "he-ipv6-proxy: %v\n", err)
	return code
}
