package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/serve"
	"github.com/spf13/cobra"
)

func newServeCmd(rc *rootContext) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Serve decrypted GHDrive vault contents over read-only HTTP or WebDAV",
	}
	cmd.AddCommand(newServeProtoCmd(rc, "http", serve.ModeHTTP))
	cmd.AddCommand(newServeProtoCmd(rc, "webdav", serve.ModeWebDAV))
	return cmd
}

func newServeProtoCmd(rc *rootContext, name string, mode serve.Mode) *cobra.Command {
	var (
		addr         string
		user         string
		passFile     string
		allowNoAuth  bool
		allowHosts   []string
		tlsCert      string
		tlsKey       string
		cacheMaxRAM  int64 = 64 * 1024 * 1024
		syncInterval time.Duration
	)

	cmd := &cobra.Command{
		Use:   name + " [remote-prefix]",
		Short: fmt.Sprintf("Serve vault files read-only over %s (supports Range scrubbing)", strings.ToUpper(name)),
		Args:  cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var prefix string
			if len(args) == 1 {
				prefix = normalizeCLIRemoteRoot(args[0])
			}

			var pass config.Secret
			if user != "" {
				p, err := loadServePassword(rc, passFile)
				if err != nil {
					return err
				}
				pass = p
			}

			cfg := serve.Config{
				Mode:         mode,
				Addr:         addr,
				Prefix:       prefix,
				User:         user,
				Pass:         pass,
				AllowNoAuth:  allowNoAuth,
				AllowHosts:   allowHosts,
				TLSCertFile:  tlsCert,
				TLSKeyFile:   tlsKey,
				CacheMaxRAM:  cacheMaxRAM,
				SyncInterval: syncInterval,
				Logger:       rc.logger,
			}

			// Validate bind/auth invariants before unlocking vault.
			if _, err := serve.NewServer(cfg, nil, nil, nil); err != nil {
				return usageErr("%v", err)
			}

			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
			}, func(app *App) error {
				srv, err := serve.NewServer(cfg, app.Engine, app.Index, app.Manifest)
				if err != nil {
					return usageErr("%v", err)
				}
				scheme := "http"
				if tlsCert != "" {
					scheme = "https"
				}
				fmt.Fprintf(rc.streams.Out, "Serving GHDrive (%s, read-only) on %s://%s/\n", name, scheme, addr)
				return srv.ListenAndServe(cmd.Context())
			})
		},
	}

	f := cmd.Flags()
	f.StringVar(&addr, "addr", "127.0.0.1:8080", "Listen address (host:port)")
	f.StringVar(&user, "user", "", "Basic Auth username (password via --pass-file, GHDRIVE_SERVE_PASS, or prompt)")
	f.StringVar(&passFile, "pass-file", "", "Path to file containing Basic Auth password")
	f.BoolVar(&allowNoAuth, "allow-no-auth", false, "Allow binding non-loopback address without authentication")
	f.StringArrayVar(&allowHosts, "allow-host", nil, "Additional allowed Host header value (DNS rebinding guard)")
	f.StringVar(&tlsCert, "tls-cert", "", "TLS certificate file (enables HTTPS)")
	f.StringVar(&tlsKey, "tls-key", "", "TLS private key file (enables HTTPS)")
	f.Var(&byteSizeValue{target: &cacheMaxRAM}, "cache-max-ram", "Maximum decrypted frame cache RAM (default 64MiB)")
	f.DurationVar(&syncInterval, "sync-interval", 0, "Optional background manifest sync interval (e.g. 60s)")
	return cmd
}

func loadServePassword(rc *rootContext, passFile string) (config.Secret, error) {
	if passFile != "" {
		b, err := os.ReadFile(passFile)
		if err != nil {
			return config.Secret{}, usageErr("read --pass-file: %v", err)
		}
		s := strings.TrimRight(string(b), "\r\n")
		zeroBytes(b)
		if s == "" {
			return config.Secret{}, usageErr("--pass-file is empty")
		}
		return config.NewSecret(s), nil
	}
	if envPass := os.Getenv("GHDRIVE_SERVE_PASS"); envPass != "" {
		return config.NewSecret(envPass), nil
	}
	if !rc.streams.IsTTYIn {
		return config.Secret{}, usageErr("Basic Auth password required via --pass-file or GHDRIVE_SERVE_PASS in non-TTY mode")
	}
	pw, err := readPassphrase(rc.streams, "Serve password: ", false, false)
	if err != nil {
		return config.Secret{}, err
	}
	defer zeroBytes(pw)
	if len(pw) == 0 {
		return config.Secret{}, usageErr("serve password cannot be empty")
	}
	return config.NewSecret(string(pw)), nil
}
