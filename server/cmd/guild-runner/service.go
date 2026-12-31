package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type registration struct {
	Server      string `json:"server"`
	Token       string `json:"token"`
	ID          string `json:"machine_id"`
	Label       string `json:"label"`
	Fingerprint string `json:"hardware_fingerprint"`
	OSVersion   string `json:"os_version"`
}

func desktopCommand(action string, in io.Reader) error {
	var r registration
	if err := json.NewDecoder(in).Decode(&r); err != nil {
		return err
	}
	if action == "detach" {
		return uninstall(r.Server, r.ID, true)
	}
	return installService(runnerConfig{Personal: true, ServerURL: r.Server, Token: r.Token, MachineID: r.ID, MachineLabel: r.Label, HardwareFingerprint: r.Fingerprint, OSVersion: r.OSVersion, PollInterval: 30 * time.Second})
}

type service struct{ name, dir, exe, config, unit string }

func serviceFor(server, id string) (service, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return service{}, err
	}
	server = strings.TrimRight(strings.TrimSpace(server), "/")
	u, err := url.Parse(server)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") || strings.TrimSpace(id) == "" || strings.ContainsAny(id, "/\\?#%\x00") || id == "." || id == ".." {
		return service{}, errors.New("invalid server or machine ID")
	}
	if u.Scheme == "http" && !strings.EqualFold(u.Hostname(), "localhost") && !net.ParseIP(u.Hostname()).IsLoopback() && os.Getenv("GUILD_ALLOW_INSECURE_PAIRING") != "1" {
		return service{}, errors.New("connector requires HTTPS outside loopback")
	}
	hash := sha256.Sum256([]byte(server + "\x00" + id))
	name := fmt.Sprintf("guild-runner-%x", hash[:12])
	dir := filepath.Join(base, "guild", "connectors", name)
	s := service{name: name, dir: dir, exe: filepath.Join(dir, "guild-runner"), config: filepath.Join(dir, "config.json"), unit: filepath.Join(base, "systemd", "user", name+".service")}
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return service{}, err
		}
		s.unit = filepath.Join(home, "Library", "LaunchAgents", name+".plist")
	case "windows":
		s.exe += ".exe"
	}
	return s, nil
}

func writePrivate(path string, data io.Reader, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".install-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, data)
	if err == nil {
		err = f.Chmod(mode)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func installService(cfg runnerConfig) error {
	s, err := serviceFor(cfg.ServerURL, cfg.MachineID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return errors.New("missing connector credential")
	}
	if cfg.Personal && cfg.HTTPListenAddr != "" {
		return errors.New("personal connector cannot expose harness HTTP")
	}
	if err := exchangeCredential(&cfg); err != nil {
		return err
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	old, err := os.ReadFile(s.config)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(old) > 0 {
		var prev runnerConfig
		if json.Unmarshal(old, &prev) != nil || prev.Personal != cfg.Personal {
			return errors.New("registration scope mismatch")
		}
	}
	if _, err = ensureLauncher(s); err != nil {
		return err
	}
	changed := !bytes.Equal(old, data)
	if changed {
		if err = writePrivate(s.config, bytes.NewReader(data), 0600); err != nil {
			return err
		}
	}
	if err = s.manage(false, changed); err != nil {
		if changed {
			if len(old) == 0 {
				_ = os.Remove(s.config)
			} else {
				_ = writePrivate(s.config, bytes.NewReader(old), 0600)
			}
		}
		return err
	}
	return nil
}

func uninstall(server, id string, personalOnly bool) error {
	s, err := serviceFor(server, id)
	if err != nil {
		return err
	}
	if _, err = os.Stat(s.config); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if personalOnly {
		data, err := os.ReadFile(s.config)
		if err != nil {
			return err
		}
		var cfg runnerConfig
		if json.Unmarshal(data, &cfg) != nil || !cfg.Personal {
			return errors.New("desktop can only detach personal registrations")
		}
	}
	if err = s.manage(true, false); err != nil {
		return err
	}
	if err = os.Remove(s.config); err != nil {
		return err
	}
	return os.RemoveAll(s.dir)
}

func command(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %w (%s)", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func unitQuote(s string) string {
	return strconv.Quote(strings.NewReplacer("%", "%%", "$", "$$").Replace(s))
}

func (s service) manage(remove, changed bool) error {
	switch runtime.GOOS {
	case "linux":
		name := filepath.Base(s.unit)
		if remove {
			if err := command("systemctl", "--user", "disable", "--now", name); err != nil {
				return err
			}
			if err := os.Remove(s.unit); err != nil {
				return err
			}
			return command("systemctl", "--user", "daemon-reload")
		}
		unit := fmt.Sprintf("[Unit]\nDescription=Guild Machine connector\n[Service]\nExecStart=%s run --config %s\nRestart=always\nRestartSec=5\n[Install]\nWantedBy=default.target\n", unitQuote(s.exe), unitQuote(s.config))
		if err := writePrivate(s.unit, strings.NewReader(unit), 0600); err != nil {
			return err
		}
		if err := command("systemctl", "--user", "enable", name); err != nil {
			return err
		}
		action := "start"
		if changed {
			action = "restart"
		}
		return command("systemctl", "--user", action, name)
	case "darwin":
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		target := domain + "/" + s.name
		if command("launchctl", "print", target) == nil {
			if !remove && !changed {
				return nil
			}
			if err := command("launchctl", "bootout", target); err != nil {
				return err
			}
		}
		if remove {
			return os.Remove(s.unit)
		}
		plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Label</key><string>%s</string><key>ProgramArguments</key><array><string>%s</string><string>run</string><string>--config</string><string>%s</string></array><key>KeepAlive</key><true/></dict></plist>`, s.name, html.EscapeString(s.exe), html.EscapeString(s.config))
		if err := writePrivate(s.unit, strings.NewReader(plist), 0600); err != nil {
			return err
		}
		return command("launchctl", "bootstrap", domain, s.unit)
	case "windows":
		return s.windowsTask(remove, changed)
	default:
		return fmt.Errorf("service installation unsupported on %s", runtime.GOOS)
	}
}

// Pass paths as environment data so PowerShell never evaluates user paths.
func (s service) windowsTask(remove, changed bool) error {
	script := `$ErrorActionPreference='Stop'
$name=$env:GUILD_TASK
$task=Get-ScheduledTask -TaskName $name -ErrorAction SilentlyContinue
if ($task -and ($env:GUILD_REMOVE -eq 'true' -or $env:GUILD_CHANGED -eq 'true')) {Stop-ScheduledTask -TaskName $name}
if ($env:GUILD_REMOVE -eq 'true') {
 if ($task) {Unregister-ScheduledTask -TaskName $name -Confirm:$false}
 exit 0
}
if (!$task) {
 $user=[System.Security.Principal.WindowsIdentity]::GetCurrent().Name
 $a=New-ScheduledTaskAction -Execute $env:GUILD_EXE -Argument ('run --config "'+$env:GUILD_CONFIG+'"')
 $t=New-ScheduledTaskTrigger -AtLogOn -User $user
 $p=New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
 $s=New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1)
 Register-ScheduledTask -TaskName $name -Action $a -Trigger $t -Principal $p -Settings $s | Out-Null
}
Start-ScheduledTask -TaskName $name`
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = append(os.Environ(), "GUILD_TASK="+s.name, "GUILD_EXE="+s.exe, "GUILD_CONFIG="+s.config, "GUILD_CHANGED="+strconv.FormatBool(changed), "GUILD_REMOVE="+strconv.FormatBool(remove))
	return cmd.Run()
}

// Exchange the member's session before any configuration reaches disk.
func exchangeCredential(cfg *runnerConfig) error {
	if strings.HasPrefix(cfg.Token, "gmc_") {
		return nil
	}
	if _, err := serviceFor(cfg.ServerURL, cfg.MachineID); err != nil {
		return err
	}
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	post := func(path string, body io.Reader) (*http.Response, error) {
		req, err := http.NewRequest("POST", strings.TrimRight(cfg.ServerURL, "/")+path, body)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode/100 != 2 {
			resp.Body.Close()
			return nil, fmt.Errorf("connector registration returned HTTP %d", resp.StatusCode)
		}
		return resp, nil
	}
	if !cfg.Personal {
		return errors.New("Team service installation requires a Team enrollment credential")
	}
	{
		data, _ := json.Marshal(map[string]string{"machine_id": cfg.MachineID, "label": cfg.MachineLabel, "hardware_fingerprint": cfg.HardwareFingerprint, "os": runtime.GOOS, "os_version": cfg.OSVersion})
		resp, err := post("/api/v1/machines", bytes.NewReader(data))
		if err != nil {
			return err
		}
		resp.Body.Close()
	}
	resp, err := post("/api/v1/machines/"+url.PathEscape(cfg.MachineID)+"/credential?scope=member", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var result struct {
		Token string `json:"token"`
	}
	if err = json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}
	if !strings.HasPrefix(result.Token, "gmc_") {
		return errors.New("missing machine credential")
	}
	cfg.Token = result.Token
	return nil
}
