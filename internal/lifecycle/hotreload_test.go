package lifecycle

import (
	"context"
	"testing"
)

type hotReloadFakeHub struct {
	*fakeHub
	applied int
}

func (h *hotReloadFakeHub) ApplyRegistry(context.Context) (bool, error) {
	h.applied++
	return false, nil
}

func TestAgentInstallUsesHotReloadWithoutRestart(t *testing.T) {
	f := newInstallFixture(t, "cn-1")
	fh := &hotReloadFakeHub{fakeHub: f.hub}
	opts := f.opts()
	opts.Hub = fh

	res, err := AgentInstall(context.Background(), opts)
	if err != nil {
		t.Fatalf("AgentInstall: %v", err)
	}
	if res.Failed() {
		t.Fatalf("expected install to succeed, got node err: %v", res.Nodes[0].Err)
	}
	if !res.RegistryChanged {
		t.Fatalf("expected RegistryChanged=true")
	}
	if res.HubRestarted {
		t.Fatalf("expected HubRestarted=false when hot-reloaded")
	}
	if !res.HubHotReloaded {
		t.Fatalf("expected HubHotReloaded=true")
	}
	if f.hub.restarts != 0 || fh.applied != 1 {
		t.Fatalf("restarts=%d applied=%d, want 0 and 1", f.hub.restarts, fh.applied)
	}
}

func TestAgentUninstallUsesHotReloadWithoutRestart(t *testing.T) {
	base := newFakeHub()
	id := machineIDFor(0)
	base.enrolled[id] = "cn-1"
	fh := &hotReloadFakeHub{fakeHub: base}
	node := &upgradeNode{
		host:     "cn-1",
		probe:    Probe{MachineID: id, Installed: true, Enrolled: true, Unit: UnitActive},
		upOutput: UninstallLocal{MachineID: id, Changed: true, RootGone: true, UnitGone: true}.Text(),
	}

	res, err := AgentUninstall(context.Background(), UninstallRunOptions{
		Targets:  []string{"cn-1"},
		Hub:      fh,
		OpenNode: func(string) NodeSession { return node },
	})
	if err != nil {
		t.Fatalf("AgentUninstall: %v", err)
	}
	if res.Failed() {
		t.Fatalf("expected uninstall to succeed, got node err: %v", res.Nodes[0].Err)
	}
	if !res.RegistryChanged || res.HubRestarted || !res.HubHotReloaded {
		t.Fatalf("got changed=%v restarted=%v hotReloaded=%v, want true/false/true",
			res.RegistryChanged, res.HubRestarted, res.HubHotReloaded)
	}
	if base.restarts != 0 || fh.applied != 1 {
		t.Fatalf("restarts=%d applied=%d, want 0 and 1", base.restarts, fh.applied)
	}
}
