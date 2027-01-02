package view

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lang315/sshgate/app/hubapi"
)

func TestPortsCard(t *testing.T) {
	a, tt, c, d := colApp(t)
	tt.SetSize(800, 900)
	r := reqN("p1", "box", "open ports 5432, 8080:80")
	r.Ports = &hubapi.Ports{Dir: "/srv/app", Ports: []hubapi.PortForward{{Local: 5432, Remote: 5432}, {Local: 8080, Remote: 80}}}
	r.Description = "the database"
	note(t, a, tt, "pending", map[string]any{"request": r})
	for _, s := range []string{"box", "PORTS", "/srv/app", "127.0.0.1:5432 → 5432 on the server", "127.0.0.1:8080 → 80 on the server",
		"While open, any program on this computer, AI agents included, can use these ports without asking.", "AI's description · unverified", "the database"} {
		if !tt.HasText(s) {
			t.Errorf("no %q: %q", s, tt.Texts())
		}
	}
	if _, ok := tt.Find("Send to tab"); ok || strings.Contains(strings.Join(tt.Texts(), "\n"), "timeout") {
		t.Errorf("a ports card offers Send to tab or a timeout: %q", tt.Texts())
	}
	// Allow has the same delay as for a command.
	d.resetCalls()
	_ = tt.Click("Allow")
	tt.flush()
	if hasCall(d, "decide") {
		t.Fatal("allowed before the delay")
	}
	adv(tt, c, time.Second)
	clickT(t, tt, "Allow")
	tt.flush()
	if !hasCall(d, "decide") {
		t.Fatal("not allowed")
	}
}

// The AI's ports show up by their state notes alone, since reading the list
// would count as activity and hold the vault open; they can only be stopped.
func TestStackTunnelRow(t *testing.T) {
	a, tt, d, _ := tunnelsApp(t, pgTunnel("stopped", 0))
	openTunnelsTab(t, a, tt)
	d.resetCalls()
	st := map[string]any{"server": "box", "id": "x1", "status": "running", "conns": 1, "stack": "/srv/app",
		"tunnel": map[string]any{"id": "x1", "kind": "local", "listenPort": 8080, "targetHost": "127.0.0.1", "targetPort": 80}}
	note(t, a, tt, "tunnels.state", st)
	const name = "L 127.0.0.1:8080 → 127.0.0.1:80"
	if !tt.HasText("AI · /srv/app") || !tt.HasText(name) || len(d.callList()) != 0 {
		t.Fatalf("%q, calls %v", tt.Texts(), d.callList())
	}
	for _, b := range []string{"Start ", "Edit ", "Delete "} {
		if _, ok := tt.Find(b + name); ok {
			t.Errorf("a Stack tunnel has %s", b)
		}
	}
	// One that failed keeps its reason until it is stopped.
	st["status"], st["error"] = "error", "connection failed"
	note(t, a, tt, "tunnels.state", st)
	if !tt.HasText("connection failed") {
		t.Fatal(tt.Texts())
	}
	clickT(t, tt, "Stop "+name)
	tt.flush()
	if got := d.sentList(); !slices.Equal(got, []string{`tunnels.stop {"id":"x1","server":"box"}`}) {
		t.Fatalf("%q", got)
	}
	note(t, a, tt, "tunnels.state", map[string]any{"server": "box", "id": "x1", "status": "stopped", "conns": 0})
	if tt.HasText("AI · /srv/app") || !tt.HasText("pg") {
		t.Fatalf("%q", tt.Texts())
	}
}
