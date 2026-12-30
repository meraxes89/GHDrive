package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/meraxes89/GHDrive/internal/config"
	"github.com/meraxes89/GHDrive/internal/gui"
	"github.com/spf13/cobra"
)

func newGUICmd(rc *rootContext) *cobra.Command {
	var (
		addr           string
		user           string
		passFile       string
		readOnly       bool
		allowLocalRoot string
		allowHosts     []string
		tlsCert        string
		tlsKey         string
		guiPath        string
		cacheRAM       int64 = 64 * 1024 * 1024
		doSync         bool
		syncInterval   time.Duration
		noOpenBrowser  bool
	)

	cmd := &cobra.Command{
		Use:   "gui",
		Short: "Start the embedded web file browser (rclone-web) for GHDrive",
		Long: `Starts an embedded web UI (rclone-web) backed directly by your GHDrive vault.

By default it binds strictly to loopback (127.0.0.1:0), enables full read/write
actions (upload, mkdir, rename, move, copy, delete, zip download), generates a
one-time ephemeral password, and exposes only the virtual 'ghdrive' remote.

Pass --read-only to disable all vault mutations.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var pass config.Secret
			if passFile != "" || os.Getenv("GHDRIVE_SERVE_PASS") != "" {
				p, err := loadServePassword(rc, passFile)
				if err != nil {
					return err
				}
				pass = p
			}

			isLoopback := gui.IsLoopbackAddr(addr)
			if !isLoopback && pass.IsEmpty() {
				p, err := loadServePassword(rc, passFile)
				if err != nil {
					return usageErr("non-loopback --addr requires explicit credentials (--pass-file or GHDRIVE_SERVE_PASS)")
				}
				pass = p
			}
			if !isLoopback && tlsCert == "" {
				fmt.Fprintln(rc.streams.Err, "warning: non-loopback --addr without TLS (--tls-cert/--tls-key) sends credentials and data unencrypted on your LAN")
			}

			return rc.runWithApp(cmd.Context(), appProfile{
				NeedRemote: true,
				NeedKey:    true,
			}, func(app *App) error {
				if doSync {
					if _, err := app.SyncGuarded(cmd.Context(), false); err != nil {
						return err
					}
				}

				var denyDirs []string
				denyDirs = append(denyDirs, app.Config.StateDir, app.Config.CacheDir)
				if cfgDir, err := os.UserConfigDir(); err == nil {
					denyDirs = append(denyDirs, cfgDir)
				}

				cfg := gui.Config{
					Addr:            addr,
					User:            user,
					Pass:            pass,
					ReadWrite:       !readOnly,
					AllowLocalRoot:  allowLocalRoot,
					DenyLocalDirs:   denyDirs,
					AllowHosts:      allowHosts,
					TLSCertFile:     tlsCert,
					TLSKeyFile:      tlsKey,
					GUIPath:         guiPath,
					CacheDir:        app.Config.CacheDir,
					FrameCacheBytes: cacheRAM,
					SyncInterval:    syncInterval,
					Logger:          rc.logger,
				}

				deps := gui.Deps{
					Engine:   app.Engine,
					Manifest: app.Manifest,
					Index:    app.Index,
					Store:    app.Store,
					BW:       rc.gf.bwLimiter,
					SyncGuarded: func(ctx context.Context) error {
						_, err := app.SyncGuarded(ctx, false)
						return err
					},
					BuildInfo: gui.BuildMetadata{
						Version: buildVersion,
					},
				}

				srv, err := gui.NewServer(cfg, deps)
				if err != nil {
					return usageErr("%v", err)
				}
				if gen := srv.EphemeralPassword(); gen != "" && rc.logCore != nil {
					rc.logCore.RegisterSecret([]byte(gen))
				}

				boundAddr, err := srv.Start(cmd.Context())
				if err != nil {
					return err
				}
				defer func() {
					shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					_ = srv.Shutdown(shutCtx)
				}()

				scheme := "http"
				if tlsCert != "" {
					scheme = "https"
				}
				baseURL := fmt.Sprintf("%s://%s", scheme, boundAddr)
				modeLabel := "read-write"
				if readOnly {
					modeLabel = "read-only"
				}

				// Print login details once to stderr (include ?url= for rclone-web, never ?pass=).
				loginURL := baseURL + "/login?url=" + baseURL
				fmt.Fprintf(rc.streams.Err, "\nGHDrive Web GUI (%s, rclone-web v%s)\n", modeLabel, gui.EmbeddedGUIVersion())
				fmt.Fprintf(rc.streams.Err, "  URL:  %s\n", loginURL)
				fmt.Fprintf(rc.streams.Err, "  User: %s\n", cfg.User)
				if gen := srv.EphemeralPassword(); gen != "" {
					fmt.Fprintf(rc.streams.Err, "  Pass: %s  (one-time ephemeral session password)\n", gen)
				} else {
					fmt.Fprintln(rc.streams.Err, "  Pass: (configured via --pass-file / GHDRIVE_SERVE_PASS)")
				}
				fmt.Fprintln(rc.streams.Err, "Press Ctrl+C to stop.")

				if !noOpenBrowser && canAutoOpenBrowser() {
					_ = openBrowserURL(loginURL)
				}

				<-cmd.Context().Done()
				return nil
			})
		},
	}

	f := cmd.Flags()
	f.StringVar(&addr, "addr", "127.0.0.1:0", "Listen address (host:port; non-loopback requires explicit auth)")
	f.StringVar(&user, "user", "ghdrive", "Basic Auth username")
	f.StringVar(&passFile, "pass-file", "", "Path to file containing Basic Auth password")
	f.BoolVar(&readOnly, "read-only", false, "Disable all mutating actions in the web GUI")
	f.StringVar(&allowLocalRoot, "allow-local-root", "", "Opt-in jailed local directory to expose alongside ghdrive:")
	f.StringArrayVar(&allowHosts, "allow-host", nil, "Additional allowed Host header value (DNS rebinding guard)")
	f.StringVar(&tlsCert, "tls-cert", "", "TLS certificate file (enables HTTPS)")
	f.StringVar(&tlsKey, "tls-key", "", "TLS private key file (enables HTTPS)")
	f.StringVar(&guiPath, "gui-path", "", "Override embedded dist.zip with a local directory or .zip")
	f.Var(&byteSizeValue{target: &cacheRAM}, "cache-ram", "Maximum decrypted frame cache RAM (default 64MiB)")
	f.BoolVar(&doSync, "sync", false, "Sync manifest from remote before starting GUI")
	f.DurationVar(&syncInterval, "sync-interval", 0, "Optional background manifest sync interval (e.g. 60s)")
	f.BoolVar(&noOpenBrowser, "no-open-browser", false, "Do not automatically open the web browser")
	return cmd
}

func canAutoOpenBrowser() bool {
	if runtime.GOOS == "android" || os.Getenv("TERMUX_VERSION") != "" {
		return false
	}
	if runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return false
	}
	return true
}

func openBrowserURL(u string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
	default:
		return exec.Command("xdg-open", u).Start()
	}
}
