package systemd

import (
	"slices"
	"strings"
	"testing"
)

func TestRenderHub(t *testing.T) {
	got, err := RenderHub(UnitOptions{Home: "/root", Binary: "/root/.nodeferry/bin/nodeferry"})
	if err != nil {
		t.Fatalf("RenderHub: %v", err)
	}
	for _, want := range []string{
		"Environment=HOME=/root",
		"ExecStart=/root/.nodeferry/bin/nodeferry hub serve",
		"TimeoutStopSec=30",
		"KillSignal=SIGTERM",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("hub unit missing %q:\n%s", want, got)
		}
	}
}

func TestRenderAgent(t *testing.T) {
	got, err := RenderAgent(UnitOptions{Home: "/root", Binary: "/root/.nodeferry/bin/nodeferry"})
	if err != nil {
		t.Fatalf("RenderAgent: %v", err)
	}
	for _, want := range []string{
		"Environment=HOME=/root",
		"ExecStart=/root/.nodeferry/bin/nodeferry agent run",
		"TimeoutStopSec=600",
		"KillSignal=SIGTERM",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("agent unit missing %q:\n%s", want, got)
		}
	}
}

func TestRenderRejectsRelativePaths(t *testing.T) {
	cases := []struct {
		name string
		opts UnitOptions
	}{
		{"relative home", UnitOptions{Home: "root", Binary: "/root/.nodeferry/bin/nodeferry"}},
		{"empty home", UnitOptions{Home: "", Binary: "/root/.nodeferry/bin/nodeferry"}},
		{"relative binary", UnitOptions{Home: "/root", Binary: "bin/nodeferry"}},
		{"empty binary", UnitOptions{Home: "/root", Binary: ""}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := RenderHub(tc.opts); err == nil {
				t.Errorf("RenderHub(%+v) succeeded, want error", tc.opts)
			}
			if _, err := RenderAgent(tc.opts); err == nil {
				t.Errorf("RenderAgent(%+v) succeeded, want error", tc.opts)
			}
		})
	}
}

func TestUnitPathAndCommands(t *testing.T) {
	if got, want := UnitPath(HubUnit), "/etc/systemd/system/nodeferry-hub.service"; got != want {
		t.Errorf("UnitPath(HubUnit) = %q, want %q", got, want)
	}
	if got, want := DaemonReload(), []string{"systemctl", "daemon-reload"}; !slices.Equal(got, want) {
		t.Errorf("DaemonReload() = %v, want %v", got, want)
	}
	if got, want := Enable(AgentUnit), []string{"systemctl", "enable", AgentUnit}; !slices.Equal(got, want) {
		t.Errorf("Enable = %v, want %v", got, want)
	}
	if got, want := DisableNow(AgentUnit), []string{"systemctl", "disable", "--now", AgentUnit}; !slices.Equal(got, want) {
		t.Errorf("DisableNow = %v, want %v", got, want)
	}
	if got, want := Start(HubUnit), []string{"systemctl", "start", HubUnit}; !slices.Equal(got, want) {
		t.Errorf("Start = %v, want %v", got, want)
	}
	if got, want := Restart(HubUnit), []string{"systemctl", "restart", HubUnit}; !slices.Equal(got, want) {
		t.Errorf("Restart = %v, want %v", got, want)
	}
	if got, want := Stop(HubUnit), []string{"systemctl", "stop", HubUnit}; !slices.Equal(got, want) {
		t.Errorf("Stop = %v, want %v", got, want)
	}
	if got, want := IsActive(HubUnit), []string{"systemctl", "is-active", HubUnit}; !slices.Equal(got, want) {
		t.Errorf("IsActive = %v, want %v", got, want)
	}
	if got, want := IsEnabled(HubUnit), []string{"systemctl", "is-enabled", HubUnit}; !slices.Equal(got, want) {
		t.Errorf("IsEnabled = %v, want %v", got, want)
	}
	if got, want := Status(HubUnit), []string{"systemctl", "status", "--no-pager", "--full", HubUnit}; !slices.Equal(got, want) {
		t.Errorf("Status = %v, want %v", got, want)
	}
}

func TestJournalAndTailFileDefaultLines(t *testing.T) {
	if got, want := Journal(HubUnit, 0), []string{"journalctl", "-u", HubUnit, "-n", "50", "--no-pager"}; !slices.Equal(got, want) {
		t.Errorf("Journal(0) = %v, want %v", got, want)
	}
	if got, want := Journal(HubUnit, -5), []string{"journalctl", "-u", HubUnit, "-n", "50", "--no-pager"}; !slices.Equal(got, want) {
		t.Errorf("Journal(-5) = %v, want %v", got, want)
	}
	if got, want := Journal(HubUnit, 120), []string{"journalctl", "-u", HubUnit, "-n", "120", "--no-pager"}; !slices.Equal(got, want) {
		t.Errorf("Journal(120) = %v, want %v", got, want)
	}
	if got, want := TailFile("/tmp/a.log", 0), []string{"tail", "-n", "50", "/tmp/a.log"}; !slices.Equal(got, want) {
		t.Errorf("TailFile(0) = %v, want %v", got, want)
	}
	if got, want := TailFile("/tmp/a.log", 20), []string{"tail", "-n", "20", "/tmp/a.log"}; !slices.Equal(got, want) {
		t.Errorf("TailFile(20) = %v, want %v", got, want)
	}
}
