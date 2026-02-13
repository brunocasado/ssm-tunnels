package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

type Tunnel struct {
	Name       string `yaml:"name"`
	Target     string `yaml:"target"`
	Parameters string `yaml:"parameters"`
	LocalHost  string `yaml:"localHost"`
}

type Config struct {
	Profile          string        `yaml:"profile"`
	DocumentName     string        `yaml:"documentName"`
	MaxAttempts      int           `yaml:"maxAttempts"`
	BaseBackoff      time.Duration `yaml:"baseBackoff"`
	MaxBackoff       time.Duration `yaml:"maxBackoff"`
	JitterRatio      float64       `yaml:"jitterRatio"`
	MinUptimeToReset time.Duration `yaml:"minUptimeToReset"` // optional: if a tunnel stays up this long, reset attempts to 0
	DNS              DNSConfig     `yaml:"dns"`
}

type DNSConfig struct {
	Mode   string `yaml:"mode"`
	Domain string `yaml:"domain"`
	Port   int    `yaml:"port"`
}

type AppConfig struct {
	Config  `yaml:",inline"`
	Tunnels []Tunnel `yaml:"tunnels"`
}

func logf(format string, args ...any) {
	ts := time.Now().Format("2006-01-02 15:04:05")
	fmt.Printf("[%s] %s\n", ts, fmt.Sprintf(format, args...))
}

func defaultConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	return filepath.Join(home, ".ssm_tunnels", "config.yaml"), nil
}

func defaultConfigContent() []byte {
	return []byte(`profile: your-aws-profile
documentName: AWS-StartPortForwardingSessionToRemoteHost
maxAttempts: 6
baseBackoff: 1s
maxBackoff: 30s
jitterRatio: 0.25
minUptimeToReset: 60s

dns:
	mode: hosts
	domain: tunnel
	port: 53535

tunnels:
	- name: postgres-15432
		target: i-xxxxxxxxxxxxxxxxx
		localHost: db.tunnel
		parameters: '{"host":["db.example.com"],"portNumber":["5432"],"localPortNumber":["15432"]}'
	- name: redis-16379
		target: i-xxxxxxxxxxxxxxxxx
		localHost: redis.tunnel
		parameters: '{"host":["redis.example.com"],"portNumber":["6379"],"localPortNumber":["16379"]}'
`)
}

func ensureDefaultConfig(path string) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, fmt.Errorf("stat config: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, fmt.Errorf("create config dir: %w", err)
	}

	if err := os.WriteFile(path, defaultConfigContent(), 0o600); err != nil {
		return false, fmt.Errorf("write config: %w", err)
	}

	return true, nil
}

func openDefaultConfig(path string) error {
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "nano"
	}

	cmd := exec.Command(editor, path)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func ensureHostsEntries(tunnels []Tunnel) (func(), error) {
	const hostsPath = "/etc/hosts"
	const marker = "ssm-tunnels"

	requested := make(map[string]struct{})
	for _, t := range tunnels {
		host := strings.TrimSpace(t.LocalHost)
		if host == "" {
			continue
		}
		if strings.Contains(host, " ") {
			return nil, fmt.Errorf("localHost for tunnel %q contains spaces", t.Name)
		}
		requested[host] = struct{}{}
	}

	if len(requested) == 0 {
		return func() {}, nil
	}

	data, err := os.ReadFile(hostsPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", hostsPath, err)
	}

	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		for _, host := range fields[1:] {
			delete(requested, host)
		}
	}

	if len(requested) > 0 {
		for host := range requested {
			lines = append(lines, fmt.Sprintf("127.0.0.1\t%s\t# %s", host, marker))
		}
		content := strings.Join(lines, "\n")
		if err := os.WriteFile(hostsPath, []byte(content), 0o644); err != nil {
			return nil, fmt.Errorf("write %s (try sudo): %w", hostsPath, err)
		}
	}

	cleanup := func() {
		data, err := os.ReadFile(hostsPath)
		if err != nil {
			logf("Hosts cleanup failed: %v", err)
			return
		}

		var filtered []string
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "# "+marker) {
				continue
			}
			filtered = append(filtered, line)
		}

		if err := os.WriteFile(hostsPath, []byte(strings.Join(filtered, "\n")), 0o644); err != nil {
			logf("Hosts cleanup failed: %v", err)
		}
	}

	return cleanup, nil
}

func ensureDNSMasq(dns DNSConfig, tunnels []Tunnel) (func(), error) {
	if _, err := exec.LookPath("dnsmasq"); err != nil {
		return nil, fmt.Errorf("dnsmasq not found in PATH")
	}

	defaultPath, err := defaultConfigPath()
	if err != nil {
		return nil, err
	}
	baseDir := filepath.Dir(defaultPath)
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("create dnsmasq dir: %w", err)
	}

	domain := strings.TrimPrefix(strings.TrimSpace(dns.Domain), ".")
	if domain == "" {
		return nil, fmt.Errorf("dns.domain is required")
	}
	port := dns.Port
	if port == 0 {
		port = 53535
	}

	suffix := "." + domain
	requested := make(map[string]struct{})
	for _, t := range tunnels {
		host := strings.TrimSpace(t.LocalHost)
		if host == "" {
			continue
		}
		if strings.Contains(host, " ") {
			return nil, fmt.Errorf("localHost for tunnel %q contains spaces", t.Name)
		}
		if !strings.HasSuffix(host, suffix) {
			return nil, fmt.Errorf("localHost %q must end with %q", host, suffix)
		}
		requested[host] = struct{}{}
	}

	if len(requested) == 0 {
		return nil, fmt.Errorf("dnsmasq mode requires at least one tunnel with localHost")
	}

	resolverDir := "/etc/resolver"
	resolverPath := filepath.Join(resolverDir, domain)
	resolverContent := fmt.Sprintf("nameserver 127.0.0.1\nport %d\n", port)
	if existing, err := os.ReadFile(resolverPath); err == nil {
		if string(existing) != resolverContent {
			return nil, fmt.Errorf("resolver %s exists with different content", resolverPath)
		}
	} else if os.IsNotExist(err) {
		mkdir := exec.Command("sudo", "mkdir", "-p", resolverDir)
		mkdir.Stdin = os.Stdin
		mkdir.Stdout = os.Stdout
		mkdir.Stderr = os.Stderr
		if err := mkdir.Run(); err != nil {
			return nil, fmt.Errorf("create %s failed: %w", resolverDir, err)
		}

		tee := exec.Command("sudo", "tee", resolverPath)
		tee.Stdin = strings.NewReader(resolverContent)
		tee.Stdout = os.Stdout
		tee.Stderr = os.Stderr
		if err := tee.Run(); err != nil {
			return nil, fmt.Errorf("write resolver %s failed: %w", resolverPath, err)
		}
	} else {
		return nil, fmt.Errorf("read resolver %s failed: %w", resolverPath, err)
	}

	hostsPath := filepath.Join(baseDir, "dnsmasq.hosts")
	var hostsLines []string
	for host := range requested {
		hostsLines = append(hostsLines, fmt.Sprintf("127.0.0.1\t%s", host))
	}
	if err := os.WriteFile(hostsPath, []byte(strings.Join(hostsLines, "\n")), 0o600); err != nil {
		return nil, fmt.Errorf("write dnsmasq hosts: %w", err)
	}

	confPath := filepath.Join(baseDir, "dnsmasq.conf")
	conf := fmt.Sprintf("port=%d\nno-daemon\nno-resolv\nbind-interfaces\nlisten-address=127.0.0.1\naddn-hosts=%s\n", port, hostsPath)
	if err := os.WriteFile(confPath, []byte(conf), 0o600); err != nil {
		return nil, fmt.Errorf("write dnsmasq conf: %w", err)
	}

	cmd := exec.Command("dnsmasq", "--conf-file="+confPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start dnsmasq: %w", err)
	}

	cleanup := func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}

	return cleanup, nil
}

func ensureDNSMasqInstalled(autoInstall bool) error {
	if _, err := exec.LookPath("dnsmasq"); err == nil {
		return nil
	}
	if !autoInstall {
		return fmt.Errorf("dnsmasq not found in PATH")
	}
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("dnsmasq not found in PATH; auto-install only supported on macOS")
	}
	if _, err := exec.LookPath("brew"); err != nil {
		return fmt.Errorf("homebrew not found; install dnsmasq manually")
	}
	logf("Installing dnsmasq via Homebrew...")
	install := exec.Command("brew", "install", "dnsmasq")
	install.Stdin = os.Stdin
	install.Stdout = os.Stdout
	install.Stderr = os.Stderr
	if err := install.Run(); err != nil {
		return fmt.Errorf("brew install dnsmasq failed: %w", err)
	}
	if _, err := exec.LookPath("dnsmasq"); err != nil {
		return fmt.Errorf("dnsmasq still not found after install")
	}
	return nil
}

func getParamValues(params string, key string) []string {
	if strings.TrimSpace(params) == "" {
		return nil
	}
	var data map[string][]string
	if err := json.Unmarshal([]byte(params), &data); err != nil {
		return nil
	}
	return data[key]
}

func printSummary(cfg Config, tunnels []Tunnel) {
	logf("Config: profile=%s", cfg.Profile)
	switch cfg.DNS.Mode {
	case "dnsmasq":
		logf("DNS: mode=dnsmasq domain=%s port=%d", cfg.DNS.Domain, cfg.DNS.Port)
	case "hosts":
		logf("DNS: mode=hosts")
	case "none":
		logf("DNS: disabled")
	default:
		logf("DNS: mode=%s", cfg.DNS.Mode)
	}
	for _, t := range tunnels {
		localPort := ""
		remotePort := ""
		remoteHost := ""
		if v := getParamValues(t.Parameters, "localPortNumber"); len(v) > 0 {
			localPort = v[0]
		}
		if v := getParamValues(t.Parameters, "portNumber"); len(v) > 0 {
			remotePort = v[0]
		}
		if v := getParamValues(t.Parameters, "host"); len(v) > 0 {
			remoteHost = v[0]
		}
		if localPort == "" {
			localPort = "?"
		}
		localAddr := fmt.Sprintf("127.0.0.1:%s", localPort)
		if strings.TrimSpace(t.LocalHost) != "" {
			localAddr = fmt.Sprintf("%s:%s", t.LocalHost, localPort)
		}
		remoteAddr := "?"
		if remoteHost != "" && remotePort != "" {
			remoteAddr = fmt.Sprintf("%s:%s", remoteHost, remotePort)
		}
		logf("Tunnel %q target=%s local=%s remote=%s", t.Name, t.Target, localAddr, remoteAddr)
	}
}

func collectLocalHosts(tunnels []Tunnel) []string {
	seen := make(map[string]struct{})
	var hosts []string
	for _, t := range tunnels {
		host := strings.TrimSpace(t.LocalHost)
		if host == "" {
			continue
		}
		if _, ok := seen[host]; ok {
			continue
		}
		seen[host] = struct{}{}
		hosts = append(hosts, host)
	}
	return hosts
}

func warnDuplicateHosts(tunnels []Tunnel) {
	seen := make(map[string]string)
	for _, t := range tunnels {
		host := strings.TrimSpace(t.LocalHost)
		if host == "" {
			continue
		}
		if prev, ok := seen[host]; ok {
			logf("Warning: localHost %q used by tunnels %q and %q", host, prev, t.Name)
			continue
		}
		seen[host] = t.Name
	}
}

func loadConfig(path string) (Config, []Tunnel, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, nil, fmt.Errorf("read config: %w", err)
	}

	var appCfg AppConfig
	if err := yaml.Unmarshal(data, &appCfg); err != nil {
		return Config{}, nil, fmt.Errorf("parse yaml: %w", err)
	}

	if appCfg.DocumentName == "" {
		appCfg.DocumentName = "AWS-StartPortForwardingSessionToRemoteHost"
	}
	if appCfg.DNS.Mode == "" {
		appCfg.DNS.Mode = "hosts"
	}
	if appCfg.DNS.Port == 0 {
		appCfg.DNS.Port = 53535
	}

	return appCfg.Config, appCfg.Tunnels, nil
}

func validateConfig(cfg Config, tunnels []Tunnel) error {
	if cfg.Profile == "" {
		return fmt.Errorf("profile is required")
	}
	if cfg.MaxAttempts <= 0 {
		return fmt.Errorf("maxAttempts must be > 0")
	}
	if cfg.BaseBackoff <= 0 {
		return fmt.Errorf("baseBackoff must be > 0")
	}
	if cfg.MaxBackoff <= 0 {
		return fmt.Errorf("maxBackoff must be > 0")
	}
	if cfg.JitterRatio < 0 || cfg.JitterRatio > 1 {
		return fmt.Errorf("jitterRatio must be between 0 and 1")
	}
	if cfg.MinUptimeToReset < 0 {
		return fmt.Errorf("minUptimeToReset must be >= 0")
	}
	if cfg.DNS.Mode != "" && cfg.DNS.Mode != "hosts" && cfg.DNS.Mode != "dnsmasq" && cfg.DNS.Mode != "none" {
		return fmt.Errorf("dns.mode must be one of: hosts, dnsmasq, none")
	}
	if cfg.DNS.Mode == "dnsmasq" {
		if strings.TrimSpace(cfg.DNS.Domain) == "" {
			return fmt.Errorf("dns.domain is required when dns.mode is dnsmasq")
		}
		if cfg.DNS.Port <= 0 || cfg.DNS.Port > 65535 {
			return fmt.Errorf("dns.port must be between 1 and 65535")
		}
	}
	if len(tunnels) == 0 {
		return fmt.Errorf("at least one tunnel is required")
	}
	for _, t := range tunnels {
		if t.Name == "" {
			return fmt.Errorf("tunnel name is required")
		}
		if t.Target == "" {
			return fmt.Errorf("tunnel %q target is required", t.Name)
		}
		if t.Parameters == "" {
			return fmt.Errorf("tunnel %q parameters are required", t.Name)
		}
	}
	return nil
}

type overrideFlags struct {
	Profile          string
	DocumentName     string
	MaxAttempts      int
	BaseBackoff      time.Duration
	MaxBackoff       time.Duration
	JitterRatio      float64
	MinUptimeToReset time.Duration
}

func applyOverrides(cfg Config, o overrideFlags) Config {
	if o.Profile != "" {
		cfg.Profile = o.Profile
	}
	if o.DocumentName != "" {
		cfg.DocumentName = o.DocumentName
	}
	if o.MaxAttempts >= 0 {
		cfg.MaxAttempts = o.MaxAttempts
	}
	if o.BaseBackoff >= 0 {
		cfg.BaseBackoff = o.BaseBackoff
	}
	if o.MaxBackoff >= 0 {
		cfg.MaxBackoff = o.MaxBackoff
	}
	if o.JitterRatio >= 0 {
		cfg.JitterRatio = o.JitterRatio
	}
	if o.MinUptimeToReset >= 0 {
		cfg.MinUptimeToReset = o.MinUptimeToReset
	}
	return cfg
}

func backoff(cfg Config, attempt int) time.Duration {
	// attempt starts at 1
	exp := float64(cfg.BaseBackoff) * math.Pow(2, float64(attempt-1))
	if time.Duration(exp) > cfg.MaxBackoff {
		exp = float64(cfg.MaxBackoff)
	}
	j := exp * cfg.JitterRatio
	// jitter in [-j, +j]
	d := exp + (rand.Float64()*2-1)*j
	if d < 0 {
		d = 0
	}
	return time.Duration(d)
}

func buildCmd(cfg Config, t Tunnel) *exec.Cmd {
	args := []string{
		"ssm", "start-session",
		"--target", t.Target,
		"--document-name", cfg.DocumentName,
		"--parameters", t.Parameters,
		"--profile", cfg.Profile,
	}
	cmd := exec.Command("aws", args...)
	// Important: keep stdio attached so Session Manager plugin can run interactively.
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd
}

func ensureSSOLogin(profile string) error {
	check := exec.Command("aws", "sts", "get-caller-identity", "--profile", profile)
	if err := check.Run(); err == nil {
		return nil
	}

	logf("SSO session missing or expired for profile '%s'. Running login...", profile)
	login := exec.Command("aws", "sso", "login", "--profile", profile)
	login.Stdin = os.Stdin
	login.Stdout = os.Stdout
	login.Stderr = os.Stderr
	if err := login.Run(); err != nil {
		logf("Browser login failed; trying device-code flow...")
		device := exec.Command("aws", "sso", "login", "--profile", profile, "--use-device-code")
		device.Stdin = os.Stdin
		device.Stdout = os.Stdout
		device.Stderr = os.Stderr
		if err := device.Run(); err != nil {
			return fmt.Errorf("aws sso login failed: %w", err)
		}
	}

	return nil
}

type exitEvent struct {
	TunnelName string
	Err        error
}

func runTunnelSupervisor(ctx context.Context, cfg Config, t Tunnel, exits chan<- exitEvent, cancelAll context.CancelFunc, wg *sync.WaitGroup) {
	defer wg.Done()

	attempts := 0

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		if attempts >= cfg.MaxAttempts {
			exits <- exitEvent{
				TunnelName: t.Name,
				Err:        fmt.Errorf("exceeded max attempts (%d)", cfg.MaxAttempts),
			}
			cancelAll() // kill everything
			return
		}

		attempts++
		logf("Starting tunnel '%s' (attempt %d/%d)...", t.Name, attempts, cfg.MaxAttempts)

		cmd := buildCmd(cfg, t)
		startedAt := time.Now()

		// Start the process
		if err := cmd.Start(); err != nil {
			logf("Tunnel '%s' failed to start: %v", t.Name, err)
			delay := backoff(cfg, attempts)
			logf("Tunnel '%s' retrying in %s...", t.Name, delay.Round(time.Millisecond))
			select {
			case <-time.After(delay):
				continue
			case <-ctx.Done():
				return
			}
		}

		// Kill process if context is cancelled
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()

		select {
		case <-ctx.Done():
			// Try terminate then kill
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-time.After(800 * time.Millisecond):
				_ = cmd.Process.Kill()
			case <-done:
			}
			return

		case err := <-done:
			uptime := time.Since(startedAt)

			// Optional: if it stayed up long enough, reset attempts counter
			if cfg.MinUptimeToReset > 0 && uptime >= cfg.MinUptimeToReset {
				attempts = 0
			}

			// If it exited "normally" (rare), still treat as disconnect and restart until max attempts
			logf("Tunnel '%s' exited after %s. err=%v", t.Name, uptime.Round(time.Second), err)

			// schedule restart with backoff based on current attempts+1
			delay := backoff(cfg, attempts+1)
			logf("Tunnel '%s' restarting in %s...", t.Name, delay.Round(time.Millisecond))

			select {
			case <-time.After(delay):
				continue
			case <-ctx.Done():
				return
			}
		}
	}
}

func main() {
	rand.Seed(time.Now().UnixNano())

	configPath := flag.String("config", "", "Path to config YAML (defaults to ~/.ssm_tunnels/config.yaml)")
	initConfig := flag.Bool("init", false, "Create default config in ~/.ssm_tunnels if missing")
	editConfig := flag.Bool("edit", false, "Open ~/.ssm_tunnels/config.yaml in editor")
	useDNS := flag.Bool("dns", false, "Use dnsmasq-based local DNS aliases")
	listHosts := flag.Bool("list-hosts", false, "List localHost aliases and exit")
	dryRun := flag.Bool("dry-run", false, "Validate config and DNS setup without starting tunnels")
	profile := flag.String("profile", "", "AWS profile override")
	target := flag.String("target", "", "SSM target override for all tunnels")
	documentName := flag.String("document-name", "", "SSM document name override")
	maxAttempts := flag.Int("max-attempts", -1, "Max attempts override")
	baseBackoff := flag.Duration("base-backoff", -1, "Base backoff override (e.g. 1s)")
	maxBackoff := flag.Duration("max-backoff", -1, "Max backoff override (e.g. 30s)")
	jitterRatio := flag.Float64("jitter-ratio", -1, "Jitter ratio override (0..1)")
	minUptimeToReset := flag.Duration("min-uptime-reset", -1, "Min uptime to reset attempts override (e.g. 60s)")
	flag.Parse()

	defaultPath, err := defaultConfigPath()
	if err != nil {
		logf("Config error: %v", err)
		os.Exit(1)
	}

	if *initConfig {
		created, err := ensureDefaultConfig(defaultPath)
		if err != nil {
			logf("Init error: %v", err)
			os.Exit(1)
		}
		if created {
			logf("Created default config at %s", defaultPath)
		} else {
			logf("Default config already exists at %s", defaultPath)
		}
		return
	}

	if *editConfig {
		if _, err := os.Stat(defaultPath); os.IsNotExist(err) {
			created, err := ensureDefaultConfig(defaultPath)
			if err != nil {
				logf("Edit error: %v", err)
				os.Exit(1)
			}
			if created {
				logf("Created default config at %s", defaultPath)
			}
		}
		if err := openDefaultConfig(defaultPath); err != nil {
			logf("Edit error: %v", err)
			os.Exit(1)
		}
		return
	}

	configFile := *configPath
	if configFile == "" {
		configFile = defaultPath
	}

	cfg, tunnels, err := loadConfig(configFile)
	if err != nil {
		logf("Config error: %v", err)
		os.Exit(1)
	}

	overrides := overrideFlags{
		Profile:          *profile,
		DocumentName:     *documentName,
		MaxAttempts:      *maxAttempts,
		BaseBackoff:      *baseBackoff,
		MaxBackoff:       *maxBackoff,
		JitterRatio:      *jitterRatio,
		MinUptimeToReset: *minUptimeToReset,
	}

	cfg = applyOverrides(cfg, overrides)
	if strings.TrimSpace(*target) != "" {
		for i := range tunnels {
			tunnels[i].Target = *target
		}
	}
	if *useDNS {
		cfg.DNS.Mode = "dnsmasq"
		if strings.TrimSpace(cfg.DNS.Domain) == "" {
			cfg.DNS.Domain = "tunnel"
		}
		if cfg.DNS.Port == 0 {
			cfg.DNS.Port = 53535
		}
	} else {
		cfg.DNS.Mode = "none"
	}
	if err := validateConfig(cfg, tunnels); err != nil {
		logf("Config error: %v", err)
		os.Exit(1)
	}

	warnDuplicateHosts(tunnels)

	if *listHosts {
		for _, host := range collectLocalHosts(tunnels) {
			fmt.Println(host)
		}
		return
	}

	if *dryRun {
		if cfg.DNS.Mode == "dnsmasq" {
			if err := ensureDNSMasqInstalled(false); err != nil {
				logf("DNS error: %v", err)
				os.Exit(1)
			}
			logf("DNS preflight ok (dnsmasq in PATH).")
		}
		printSummary(cfg, tunnels)
		logf("Dry run complete. No tunnels started.")
		return
	}

	printSummary(cfg, tunnels)

	cleanupNetwork := func() {}
	switch cfg.DNS.Mode {
	case "", "hosts":
		cleanupHosts, err := ensureHostsEntries(tunnels)
		if err != nil {
			logf("Hosts error: %v", err)
			os.Exit(1)
		}
		cleanupNetwork = cleanupHosts
	case "dnsmasq":
		if err := ensureDNSMasqInstalled(true); err != nil {
			logf("DNS error: %v", err)
			os.Exit(1)
		}
		cleanupDNS, err := ensureDNSMasq(cfg.DNS, tunnels)
		if err != nil {
			logf("DNS error: %v", err)
			os.Exit(1)
		}
		cleanupNetwork = cleanupDNS
	case "none":
		// no network aliasing
	default:
		logf("Config error: unsupported dns.mode %q", cfg.DNS.Mode)
		os.Exit(1)
	}
	defer cleanupNetwork()

	if err := ensureSSOLogin(cfg.Profile); err != nil {
		logf("Auth error: %v", err)
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Stop on Ctrl+C / SIGTERM
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		logf("Received signal. Stopping all tunnels...")
		cancel()
	}()

	exits := make(chan exitEvent, 10)
	var wg sync.WaitGroup

	for _, t := range tunnels {
		wg.Add(1)
		go runTunnelSupervisor(ctx, cfg, t, exits, cancel, &wg)
	}

	// If any tunnel exceeds max attempts, we cancel all and exit non-zero.
	go func() {
		for ev := range exits {
			if ev.Err != nil {
				logf("Tunnel '%s' fatal: %v", ev.TunnelName, ev.Err)
			}
		}
	}()

	wg.Wait()
	logf("All tunnels stopped.")
}
