package config

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Config struct {
	Host                 string
	DBPath               string
	DataDir              string
	Dashboard            string
	PanelURL             string
	Secret               string
	Port                 int
	AdminPassword        string
	AllowPrivateNetworks bool
	ShowVersion          bool
}

func Load() *Config {
	cfg := &Config{}
	registerFlags(flag.CommandLine, cfg)
	flag.Parse()

	home, _ := os.UserHomeDir()
	defaultDir := filepath.Join(home, ".cyrene-gateway")
	cfg.DataDir = expandHomeDir(strings.TrimSpace(cfg.DataDir), home)
	if cfg.DataDir == "" {
		cfg.DataDir = defaultDir
	}
	cfg.Dashboard = expandHomeDir(strings.TrimSpace(cfg.Dashboard), home)
	cfg.DBPath = filepath.Join(cfg.DataDir, "data.sqlite")

	return cfg
}

func expandHomeDir(p, home string) string {
	if home != "" && (p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`)) {
		if p == "~" {
			return home
		}
		return filepath.Join(home, p[2:])
	}
	return p
}

func registerFlags(fs *flag.FlagSet, cfg *Config) {
	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintf(out, "Cyrene Gateway - High-performance LLM API gateway with embedded Solid.js console\n\n")
		fmt.Fprintf(out, "Usage:\n  %s [flags]\n\n", filepath.Base(os.Args[0]))
		fmt.Fprintf(out, "Server Flags:\n")
		fmt.Fprintf(out, "  -host string\n    \tHost/IP to bind the gateway (default %q, env: CYRENE_HOST)\n", envOrDefault("CYRENE_HOST", "0.0.0.0"))
		fmt.Fprintf(out, "  -port int\n    \tPort to bind the gateway (default %d, env: CYRENE_PORT)\n", envIntOrDefault("CYRENE_PORT", 20128))
		fmt.Fprintf(out, "  -data-dir string\n    \tData directory for database, panel cache and secrets (default ~/.cyrene-gateway, env: CYRENE_DATA_DIR)\n\n")
		fmt.Fprintf(out, "Security Flags:\n")
		fmt.Fprintf(out, "  -secret string\n    \tHMAC master secret for signing API keys and session tokens (env: CYRENE_SECRET)\n")
		fmt.Fprintf(out, "  -admin-password string\n    \tInitial admin password override (env: CYRENE_ADMIN_PASSWORD)\n")
		fmt.Fprintf(out, "  -allow-private-networks\n    \tAllow upstream proxying to private/loopback IP addresses (for local testing/mock servers, env: CYRENE_ALLOW_PRIVATE_NETWORKS)\n\n")
		fmt.Fprintf(out, "  -dashboard string\n    \tLocal directory to serve dashboard from for dev mode (empty=use embedded, env: CYRENE_DASHBOARD)\n")
		fmt.Fprintf(out, "  -panel-url string\n    \tURL to download updated panel (dist.zip auto-extracted, or single HTML; empty=use embedded, env: CYRENE_PANEL_URL)\n\n")
		fmt.Fprintf(out, "General Flags:\n")
		fmt.Fprintf(out, "  -v, -version\n    \tPrint version and exit\n")
		fmt.Fprintf(out, "  -h, -help\n    \tShow this help message\n")
	}

	fs.StringVar(&cfg.Host, "host", envOrDefault("CYRENE_HOST", "0.0.0.0"), "Host/IP to bind the gateway (env: CYRENE_HOST)")
	fs.StringVar(&cfg.DataDir, "data-dir", envOrDefault("CYRENE_DATA_DIR", ""), "Data directory for database, panel cache and secrets (default ~/.cyrene-gateway, env: CYRENE_DATA_DIR)")
	fs.IntVar(&cfg.Port, "port", envIntOrDefault("CYRENE_PORT", 20128), "Port to bind the gateway (env: CYRENE_PORT)")
	fs.StringVar(&cfg.Dashboard, "dashboard", envOrDefault("CYRENE_DASHBOARD", ""), "Local directory to serve dashboard from for dev mode (empty=use embedded, env: CYRENE_DASHBOARD)")
	fs.StringVar(&cfg.PanelURL, "panel-url", envOrDefault("CYRENE_PANEL_URL", ""), "URL to download updated panel (dist.zip auto-extracted, or single HTML; empty=use embedded, env: CYRENE_PANEL_URL)")
	fs.StringVar(&cfg.Secret, "secret", envOrDefault("CYRENE_SECRET", ""), "HMAC master secret for signing API keys and session tokens (env: CYRENE_SECRET)")
	fs.StringVar(&cfg.AdminPassword, "admin-password", envOrDefault("CYRENE_ADMIN_PASSWORD", ""), "Initial admin password override (env: CYRENE_ADMIN_PASSWORD)")
	fs.BoolVar(&cfg.AllowPrivateNetworks, "allow-private-networks", envOrDefault("CYRENE_ALLOW_PRIVATE_NETWORKS", "") == "true" || envOrDefault("CYRENE_ALLOW_PRIVATE_NETWORKS", "") == "1", "Allow upstream proxying to private/loopback IP addresses (for local testing/mock servers, env: CYRENE_ALLOW_PRIVATE_NETWORKS)")
	fs.BoolVar(&cfg.ShowVersion, "v", false, "Print version and exit")
	fs.BoolVar(&cfg.ShowVersion, "version", false, "Print version and exit")
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envIntOrDefault(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}
