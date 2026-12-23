package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jentfoo/ajent-swarm/pkg/remote"
)

const agentConfigName = "agent.json"
const agentUnitName = "ajent-swarm-agent.service"

// DefaultAgentConfigPath returns the per-user saved credential location.
func DefaultAgentConfigPath() string {
	dir, err := agentConfigDir("")
	if err != nil {
		return ""
	}
	return filepath.Join(dir, agentConfigName)
}

// AgentInstallOptions configures one-time per-user service installation.
type AgentInstallOptions struct {
	Server            string
	RegistrationToken string
	ConfigDir         string
	UnitDir           string
	HTTPClient        *http.Client
	Systemctl         func(context.Context, ...string) error
	Stdout            io.Writer
}

// InstallAgent redeems a grant, saves its credential, and enables a user service.
func InstallAgent(ctx context.Context, opts AgentInstallOptions) error {
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	configDir, err := agentConfigDir(opts.ConfigDir)
	if err != nil {
		return err
	}
	configPath := filepath.Join(configDir, agentConfigName)
	if _, err := os.Stat(configPath); err == nil {
		return fmt.Errorf("agent is already configured at %s; refusing to replace it", configPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	unitDir := opts.UnitDir
	if unitDir == "" {
		unitDir = filepath.Join(configDir, "..", "systemd", "user")
	}
	unitPath := filepath.Join(unitDir, agentUnitName)
	if _, err := os.Stat(unitPath); err == nil {
		return fmt.Errorf("systemd user unit already exists at %s; refusing to replace it", unitPath)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	enrollment, err := remote.Redeem(ctx, opts.HTTPClient, opts.Server, opts.RegistrationToken)
	if err != nil {
		return err
	}
	if err := saveEnrollment(configPath, enrollment); err != nil {
		return err
	}
	cleanupConfig := true
	defer func() {
		if cleanupConfig {
			_ = os.Remove(configPath)
		}
	}()
	if err := os.MkdirAll(unitDir, 0o700); err != nil {
		return fmt.Errorf("create systemd user directory: %w", err)
	}
	if err := writeAgentUnit(unitPath, configPath); err != nil {
		return err
	}
	cleanupUnit := true
	defer func() {
		if cleanupUnit {
			_ = os.Remove(unitPath)
		}
	}()
	systemctl := opts.Systemctl
	if systemctl == nil {
		systemctl = runSystemctl
	}
	if err := systemctl(ctx, "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("reload systemd user units: %w", err)
	}
	if err := systemctl(ctx, "--user", "enable", "--now", agentUnitName); err != nil {
		return fmt.Errorf("enable ajent-swarm-agent: %w", err)
	}
	cleanupConfig = false
	cleanupUnit = false
	_, _ = fmt.Fprintf(opts.Stdout, "Enrolled %s (%s).\nEnabled %s.\nCredential: %s\n", enrollment.Name, enrollment.HostID, agentUnitName, configPath)
	return nil
}

func agentConfigDir(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config directory: %w", err)
	}
	return filepath.Join(dir, "ajent-swarm"), nil
}

func saveEnrollment(path string, enrollment remote.Enrollment) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create agent config directory: %w", err)
	}
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(enrollment, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("save agent credential: %w", err)
	}
	ok := false
	defer func() {
		_ = file.Close()
		if !ok {
			_ = os.Remove(path)
		}
	}()
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

func loadEnrollment(path string) (remote.Enrollment, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return remote.Enrollment{}, fmt.Errorf("read agent config %s: %w", path, err)
	}
	var enrollment remote.Enrollment
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&enrollment); err != nil {
		return remote.Enrollment{}, fmt.Errorf("decode agent config: %w", err)
	}
	if enrollment.Server == "" || enrollment.Token == "" {
		return remote.Enrollment{}, errors.New("agent config needs server and token")
	}
	return enrollment, nil
}

func writeAgentUnit(path, configPath string) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return err
	}
	unit := fmt.Sprintf(`[Unit]
Description=ajent-swarm outbound agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=%s agent --config %s
Restart=on-failure
RestartSec=5s
NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=default.target
`, systemdQuote(executable), systemdQuote(configPath))
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("save systemd user unit (already exists?): %w", err)
	}
	ok := false
	defer func() {
		_ = file.Close()
		if !ok {
			_ = os.Remove(path)
		}
	}()
	if _, err := file.WriteString(unit); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}

func runSystemctl(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

func systemdQuote(value string) string {
	// ExecStart has its own quoting, percent, and environment expansion rules.
	value = strings.NewReplacer(
		"\\", "\\\\", "\"", "\\\"", "\n", "\\n", "\r", "\\r", "\t", "\\t",
		"%", "%%", "$", "$$",
	).Replace(value)
	return "\"" + value + "\""
}
