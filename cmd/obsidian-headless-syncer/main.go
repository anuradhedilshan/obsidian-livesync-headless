package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/anuradhe/obsidian-headless-syncer/internal/config"
	"github.com/anuradhe/obsidian-headless-syncer/internal/logbuf"
	"github.com/anuradhe/obsidian-headless-syncer/internal/mcp"
	"github.com/anuradhe/obsidian-headless-syncer/internal/memindex"
	"github.com/anuradhe/obsidian-headless-syncer/internal/store"
	"github.com/anuradhe/obsidian-headless-syncer/internal/sync"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newRootCmd() *cobra.Command {
	var configPath string
	var uriPassphrase string
	var debugMode bool
	var flagCfg = config.DefaultConfig()

	root := &cobra.Command{
		Use:          "obsidian-headless-syncer",
		Short:        "Headless Go S3/R2 syncer, unencrypted vault mirror, SQLite metadata DB, and MCP server for Obsidian LiveSync",
		Version:      fmt.Sprintf("%s (commit=%s, built=%s)", version, commit, date),
		SilenceUsage: true,
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			if !debugMode && os.Getenv("LIVESYNC_DEBUG") == "true" {
				debugMode = true
			}
			level := slog.LevelInfo
			if debugMode {
				level = slog.LevelDebug
			}
			slog.SetDefault(slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, logbuf.Default()), &slog.HandlerOptions{Level: level})))
		},
	}

	pf := root.PersistentFlags()
	pf.BoolVarP(&debugMode, "debug", "d", false, "Enable verbose debug logging (or set LIVESYNC_DEBUG=true)")
	pf.StringVar(&configPath, "config", "./data/config.yaml", "Path to YAML config file")
	pf.StringVar(&flagCfg.VaultDir, "vault", flagCfg.VaultDir, "Path to unencrypted local vault directory")
	pf.StringVar(&flagCfg.DBPath, "db", flagCfg.DBPath, "Path to SQLite metadata.db")
	pf.StringVar(&flagCfg.SetupURI, "setup-uri", "", "LiveSync Setup URI (obsidian://setuplivesync?...)")
	pf.StringVar(&uriPassphrase, "uri-passphrase", "", "Passphrase to decrypt Setup URI (defaults to --passphrase)")
	pf.StringVar(&flagCfg.S3.Endpoint, "s3-endpoint", "", "S3/R2 endpoint URL")
	pf.StringVar(&flagCfg.S3.Region, "s3-region", flagCfg.S3.Region, "S3/R2 region (auto for Cloudflare R2)")
	pf.StringVar(&flagCfg.S3.Bucket, "s3-bucket", "", "S3/R2 bucket name")
	pf.StringVar(&flagCfg.S3.Prefix, "s3-prefix", "", "S3/R2 key prefix")
	pf.StringVar(&flagCfg.S3.AccessKey, "s3-access-key", "", "S3/R2 access key ID")
	pf.StringVar(&flagCfg.S3.SecretKey, "s3-secret-key", "", "S3/R2 secret access key")
	pf.BoolVar(&flagCfg.S3.ForcePathStyle, "s3-path-style", false, "Use path-style S3 addressing")
	pf.StringVar(&flagCfg.Crypto.Passphrase, "passphrase", "", "E2EE passphrase")
	pf.BoolVar(&flagCfg.Crypto.Encrypt, "encrypt", flagCfg.Crypto.Encrypt, "Enable E2EE")
	pf.StringVar((*string)(&flagCfg.Sync.Sequence), "sync-sequence", string(flagCfg.Sync.Sequence), "pull-then-push | push-then-pull | pull-only | push-only")
	pf.DurationVar(&flagCfg.Sync.PullInterval, "pull-interval", flagCfg.Sync.PullInterval, "Time-based S3 pull interval (0 to disable)")
	pf.DurationVar(&flagCfg.Sync.PushInterval, "push-interval", flagCfg.Sync.PushInterval, "Time-based S3 push interval (0 to disable)")
	pf.BoolVar(&flagCfg.Sync.WatchFS, "watch-fs", flagCfg.Sync.WatchFS, "Watch local vault directory for edits")
	pf.BoolVar(&flagCfg.Sync.PushOnFSEvent, "push-on-fs-event", flagCfg.Sync.PushOnFSEvent, "Trigger sync on local filesystem events")
	pf.BoolVar(&flagCfg.Sync.PushOnMCPWrite, "push-on-mcp-write", flagCfg.Sync.PushOnMCPWrite, "Trigger sync on MCP writes")
	pf.BoolVar(&flagCfg.Sync.PullBeforeMCPRead, "pull-before-mcp-read", flagCfg.Sync.PullBeforeMCPRead, "Pull R2 before MCP read_note")
	pf.DurationVar(&flagCfg.Sync.Debounce, "debounce", flagCfg.Sync.Debounce, "Debounce duration for event-triggered sync")
	pf.StringVar((*string)(&flagCfg.Sync.ConflictPolicy), "conflict-policy", string(flagCfg.Sync.ConflictPolicy), "auto-merge | keep-both | remote-wins | local-wins")
	pf.BoolVar(&flagCfg.Sync.SyncHiddenFiles, "sync-hidden", flagCfg.Sync.SyncHiddenFiles, "Sync hidden dotfiles (i:)")
	pf.BoolVar(&flagCfg.Sync.SyncCustomisations, "sync-customisations", flagCfg.Sync.SyncCustomisations, "Sync .obsidian/ customisations (ix:)")
	pf.BoolVar(&flagCfg.MCP.Enabled, "mcp", flagCfg.MCP.Enabled, "Enable HTTP/SSE MCP server in daemon mode")
	pf.StringVar(&flagCfg.MCP.Addr, "mcp-addr", flagCfg.MCP.Addr, "HTTP listen address for MCP + /healthz")
	pf.StringVar(&flagCfg.MCP.AuthToken, "mcp-auth-token", "", "Bearer/API token for MCP HTTP authentication")
	pf.BoolVar(&flagCfg.MCP.AllowConfigWrite, "mcp-allow-config-write", flagCfg.MCP.AllowConfigWrite, "Allow MCP update_config tool")
	pf.StringVar(&flagCfg.MCP.ProxyUpstream, "mcp-proxy-upstream", "", "Optional upstream HTTP URL to reverse-proxy non-MCP routes")
	pf.BoolVar(&flagCfg.MCP.OAuthEnabled, "mcp-oauth", flagCfg.MCP.OAuthEnabled, "Enable built-in OAuth 2.1 + PKCE endpoints and web auth UI for MCP")
	pf.StringVar(&flagCfg.MCP.OAuthIssuer, "mcp-oauth-issuer", "", "Optional explicit OAuth issuer base URL (auto-detected from request if empty)")
	pf.StringVar(&flagCfg.MCP.OAuthPassword, "mcp-oauth-password", "", "Password for OAuth/Web UI login (defaults to --mcp-auth-token)")

	resolveConfig := func(cmd *cobra.Command) (*config.Config, error) {
		cfg, err := config.LoadFromFile(configPath)
		if err != nil {
			return nil, err
		}
		if err := cfg.ApplyEnv(); err != nil {
			return nil, err
		}
		// Apply explicitly passed CLI flags over env/file
		fset := cmd.Flags()
		if fset.Changed("vault") {
			cfg.VaultDir = flagCfg.VaultDir
		}
		if fset.Changed("db") {
			cfg.DBPath = flagCfg.DBPath
		}
		if fset.Changed("setup-uri") {
			cfg.SetupURI = flagCfg.SetupURI
		}
		if fset.Changed("s3-endpoint") {
			cfg.S3.Endpoint = flagCfg.S3.Endpoint
		}
		if fset.Changed("s3-region") {
			cfg.S3.Region = flagCfg.S3.Region
		}
		if fset.Changed("s3-bucket") {
			cfg.S3.Bucket = flagCfg.S3.Bucket
		}
		if fset.Changed("s3-prefix") {
			cfg.S3.Prefix = flagCfg.S3.Prefix
		}
		if fset.Changed("s3-access-key") {
			cfg.S3.AccessKey = flagCfg.S3.AccessKey
		}
		if fset.Changed("s3-secret-key") {
			cfg.S3.SecretKey = flagCfg.S3.SecretKey
		}
		if fset.Changed("s3-path-style") {
			cfg.S3.ForcePathStyle = flagCfg.S3.ForcePathStyle
		}
		if fset.Changed("passphrase") {
			cfg.Crypto.Passphrase = flagCfg.Crypto.Passphrase
		}
		if fset.Changed("encrypt") {
			cfg.Crypto.Encrypt = flagCfg.Crypto.Encrypt
		}
		if fset.Changed("sync-sequence") {
			cfg.Sync.Sequence = flagCfg.Sync.Sequence
		}
		if fset.Changed("pull-interval") {
			cfg.Sync.PullInterval = flagCfg.Sync.PullInterval
		}
		if fset.Changed("push-interval") {
			cfg.Sync.PushInterval = flagCfg.Sync.PushInterval
		}
		if fset.Changed("watch-fs") {
			cfg.Sync.WatchFS = flagCfg.Sync.WatchFS
		}
		if fset.Changed("push-on-fs-event") {
			cfg.Sync.PushOnFSEvent = flagCfg.Sync.PushOnFSEvent
		}
		if fset.Changed("push-on-mcp-write") {
			cfg.Sync.PushOnMCPWrite = flagCfg.Sync.PushOnMCPWrite
		}
		if fset.Changed("pull-before-mcp-read") {
			cfg.Sync.PullBeforeMCPRead = flagCfg.Sync.PullBeforeMCPRead
		}
		if fset.Changed("debounce") {
			cfg.Sync.Debounce = flagCfg.Sync.Debounce
		}
		if fset.Changed("conflict-policy") {
			cfg.Sync.ConflictPolicy = flagCfg.Sync.ConflictPolicy
		}
		if fset.Changed("sync-hidden") {
			cfg.Sync.SyncHiddenFiles = flagCfg.Sync.SyncHiddenFiles
		}
		if fset.Changed("sync-customisations") {
			cfg.Sync.SyncCustomisations = flagCfg.Sync.SyncCustomisations
		}
		if fset.Changed("mcp") {
			cfg.MCP.Enabled = flagCfg.MCP.Enabled
		}
		if fset.Changed("mcp-addr") {
			cfg.MCP.Addr = flagCfg.MCP.Addr
		}
		if fset.Changed("mcp-auth-token") {
			cfg.MCP.AuthToken = flagCfg.MCP.AuthToken
		}
		if fset.Changed("mcp-allow-config-write") {
			cfg.MCP.AllowConfigWrite = flagCfg.MCP.AllowConfigWrite
		}
		if fset.Changed("mcp-proxy-upstream") {
			cfg.MCP.ProxyUpstream = flagCfg.MCP.ProxyUpstream
		}
		if fset.Changed("mcp-oauth") {
			cfg.MCP.OAuthEnabled = flagCfg.MCP.OAuthEnabled
		}
		if fset.Changed("mcp-oauth-issuer") {
			cfg.MCP.OAuthIssuer = flagCfg.MCP.OAuthIssuer
		}
		if fset.Changed("mcp-oauth-password") {
			cfg.MCP.OAuthPassword = flagCfg.MCP.OAuthPassword
		}

		if cfg.SetupURI != "" {
			pass := uriPassphrase
			if pass == "" {
				pass = cfg.Crypto.Passphrase
			}
			if pass == "" {
				pass = os.Getenv("LIVESYNC_URI_PASSPHRASE")
			}
			if err := config.DecodeSetupURI(cfg.SetupURI, pass, cfg); err != nil {
				return nil, err
			}
		}
		return cfg, nil
	}

	openRuntime := func(ctx context.Context, cfg *config.Config, allowUnconfigured bool) (*store.DB, *memindex.Index, *sync.Engine, error) {
		if !allowUnconfigured {
			if err := cfg.Validate(); err != nil {
				return nil, nil, nil, err
			}
		}
		db, err := store.Open(cfg.DBPath)
		if err != nil {
			return nil, nil, nil, err
		}
		idx := memindex.New()
		eng, err := sync.NewEngine(ctx, cfg, db, idx, slog.Default())
		if err != nil {
			_ = db.Close()
			return nil, nil, nil, err
		}
		return db, idx, eng, nil
	}

	// init
	root.AddCommand(&cobra.Command{
		Use:   "init",
		Short: "Save resolved configuration to config.yaml",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			if err := cfg.Validate(); err != nil {
				return err
			}
			if err := cfg.Save(configPath); err != nil {
				return err
			}
			fmt.Printf("Saved configuration to %s\n", configPath)
			return nil
		},
	})

	// setup <uri>
	root.AddCommand(&cobra.Command{
		Use:   "setup <setup-uri>",
		Short: "Decode a LiveSync Setup URI and save config.yaml",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			pass := uriPassphrase
			if pass == "" {
				pass = cfg.Crypto.Passphrase
			}
			if pass == "" {
				pass = os.Getenv("LIVESYNC_URI_PASSPHRASE")
			}
			err = config.DecodeSetupURI(args[0], pass, cfg)
			if err != nil && pass == "" {
				if fi, stErr := os.Stdin.Stat(); stErr == nil && (fi.Mode()&os.ModeCharDevice) != 0 {
					fmt.Fprint(os.Stderr, "Setup URI is encrypted. Enter Setup URI passphrase: ")
					line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
					pass = strings.TrimRight(line, "\r\n")
					if pass != "" {
						err = config.DecodeSetupURI(args[0], pass, cfg)
					}
				} else {
					return fmt.Errorf("setup URI is encrypted; pass --uri-passphrase \"...\" or set LIVESYNC_URI_PASSPHRASE: %w", err)
				}
			}
			if err != nil {
				return err
			}
			if err := cfg.Validate(); err != nil {
				return err
			}
			if err := cfg.Save(configPath); err != nil {
				return err
			}
			fmt.Printf("Imported Setup URI and saved configuration to %s\n", configPath)
			return nil
		},
	})

	// config subcommands
	cfgCmd := &cobra.Command{Use: "config", Short: "Inspect and validate configuration"}
	var redact bool
	showCmd := &cobra.Command{
		Use:   "show",
		Short: "Print resolved configuration",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			if redact {
				cfg = cfg.Redact()
			}
			b, _ := yaml.Marshal(cfg)
			fmt.Print(string(b))
			return nil
		},
	}
	showCmd.Flags().BoolVar(&redact, "redact", true, "Mask sensitive secrets")
	cfgCmd.AddCommand(showCmd)
	cfgCmd.AddCommand(&cobra.Command{
		Use:   "validate",
		Short: "Validate config and test S3/R2 connectivity",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			db, _, eng, err := openRuntime(cmd.Context(), cfg, false)
			if err != nil {
				return err
			}
			defer db.Close()
			if err := eng.TestConnection(cmd.Context()); err != nil {
				return err
			}
			fmt.Println("Configuration and R2 connection valid.")
			return nil
		},
	})
	root.AddCommand(cfgCmd)

	// pull / push / sync
	var pullForce bool
	pullCmd := &cobra.Command{
		Use:   "pull",
		Short: "Pull unseen R2 journals into SQLite and unencrypted local vault (use -f/--force to reset state and re-pull all)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			db, _, eng, err := openRuntime(cmd.Context(), cfg, false)
			if err != nil {
				return err
			}
			defer db.Close()
			var n int
			if pullForce {
				n, err = eng.FetchForce(cmd.Context())
			} else {
				n, err = eng.Pull(cmd.Context())
			}
			if err != nil {
				return err
			}
			fmt.Printf("Pulled %d document updates.\n", n)
			return nil
		},
	}
	pullCmd.Flags().BoolVarP(&pullForce, "force", "f", false, "Reset local sync state and re-pull everything from R2")
	root.AddCommand(pullCmd)

	root.AddCommand(&cobra.Command{
		Use:   "push",
		Short: "Push local vault changes as an encrypted R2 journal pack",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			db, _, eng, err := openRuntime(cmd.Context(), cfg, false)
			if err != nil {
				return err
			}
			defer db.Close()
			n, err := eng.Push(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Printf("Pushed %d files.\n", n)
			return nil
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "sync",
		Short: "Run one sync cycle in the configured sequence",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			db, _, eng, err := openRuntime(cmd.Context(), cfg, false)
			if err != nil {
				return err
			}
			defer db.Close()
			pulled, pushed, err := eng.Sync(cmd.Context(), cfg.Sync.Sequence)
			if err != nil {
				return err
			}
			fmt.Printf("Sync complete: pulled=%d pushed=%d\n", pulled, pushed)
			return nil
		},
	})

	// daemon
	root.AddCommand(&cobra.Command{
		Use:   "daemon",
		Short: "Run long-running time + event syncer and optional MCP HTTP/SSE server",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			db, idx, eng, err := openRuntime(ctx, cfg, cfg.MCP.Enabled)
			if err != nil {
				return err
			}
			defer db.Close()

			var httpSrv *http.Server
			if cfg.MCP.Enabled {
				mcpSrv := mcp.NewServer(eng, db, idx)
				httpSrv = &http.Server{
					Addr:    cfg.MCP.Addr,
					Handler: mcpSrv.HTTPHandler(),
				}
				go func() {
					slog.Info("starting MCP HTTP/SSE + /healthz server", "addr", cfg.MCP.Addr)
					if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
						slog.Error("MCP HTTP server failed", "err", err)
					}
				}()
			}

			err = eng.RunDaemon(ctx)
			if httpSrv != nil {
				shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = httpSrv.Shutdown(shutCtx)
			}
			return err
		},
	})

	// mcp (standalone stdio)
	root.AddCommand(&cobra.Command{
		Use:   "mcp",
		Short: "Run standalone MCP server over stdio",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			db, idx, eng, err := openRuntime(cmd.Context(), cfg, true)
			if err != nil {
				return err
			}
			defer db.Close()
			return mcp.NewServer(eng, db, idx).ServeStdio()
		},
	})

	// Inspection & recovery commands
	root.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show sync status and counts",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			db, idx, eng, err := openRuntime(cmd.Context(), cfg, true)
			if err != nil {
				return err
			}
			defer db.Close()
			_ = idx
			b, _ := json.MarshalIndent(eng.Status(), "", "  ")
			fmt.Println(string(b))
			return nil
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "ls [prefix]",
		Short: "List active files in the metadata index",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			db, err := store.Open(cfg.DBPath)
			if err != nil {
				return err
			}
			defer db.Close()
			idx := memindex.New()
			if err := idx.LoadFromDB(db); err != nil {
				return err
			}
			prefix := ""
			if len(args) > 0 {
				prefix = args[0]
			}
			for _, n := range idx.Locate(memindex.LocateQuery{PathPrefix: prefix, Limit: 10000}) {
				fmt.Printf("%s\t%dB\t%s\n", n.Path, n.Size, n.SyncStatus)
			}
			return nil
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "cat <path>",
		Short: "Print an unencrypted vault file to stdout",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			db, idx, eng, err := openRuntime(cmd.Context(), cfg, true)
			if err != nil {
				return err
			}
			defer db.Close()
			_ = idx
			b, _, err := eng.VaultFS().ReadFile(args[0])
			if err != nil {
				return err
			}
			fmt.Print(string(b))
			return nil
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "info <path>",
		Short: "Show metadata, headings, tags, and links for a file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			db, err := store.Open(cfg.DBPath)
			if err != nil {
				return err
			}
			defer db.Close()
			idx := memindex.New()
			if err := idx.LoadFromDB(db); err != nil {
				return err
			}
			n, ok := idx.Get(strings.TrimPrefix(args[0], "./"))
			if !ok {
				return fmt.Errorf("file %q not found in metadata index", args[0])
			}
			b, _ := json.MarshalIndent(n, "", "  ")
			fmt.Println(string(b))
			return nil
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "resolve <path>",
		Short: "Mark a conflict resolved for <path>",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			db, _, eng, err := openRuntime(cmd.Context(), cfg, false)
			if err != nil {
				return err
			}
			defer db.Close()
			return eng.ResolveConflict(args[0])
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "journal-skip <journal-key>",
		Short: "Skip a specific stopped/failed R2 journal and allow pull to resume",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := resolveConfig(cmd)
			if err != nil {
				return err
			}
			db, _, eng, err := openRuntime(cmd.Context(), cfg, false)
			if err != nil {
				return err
			}
			defer db.Close()
			if err := eng.JournalSkip(args[0]); err != nil {
				return err
			}
			fmt.Printf("Skipped journal %s\n", args[0])
			return nil
		},
	})

	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print version, commit, and build date",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("obsidian-headless-syncer %s (commit=%s, built=%s)\n", version, commit, date)
		},
	})

	return root
}
