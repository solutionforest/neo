package state

import (
	"strings"
	"testing"

	"github.com/vxero/neo/internal/ssh/sshtest"
)

func TestLoadOrInit(t *testing.T) {
	t.Run("creates state on a new server", func(t *testing.T) {
		srv := sshtest.New(t)
		st, err := LoadOrInit(srv.Connect("deploy"), "203.0.113.10")
		if err != nil {
			t.Fatal(err)
		}
		if !st.Initialized || st.ServerIP != "203.0.113.10" || srv.Read("etc/neo/state.json") == "" {
			t.Errorf("state not initialized: %+v", st)
		}
	})
	t.Run("keeps existing apps", func(t *testing.T) {
		srv := sshtest.New(t)
		srv.Write("etc/neo/state.json", `{"initialized":true,"apps":{"shop":{"name":"shop"}}}`)
		st, err := LoadOrInit(srv.Connect("deploy"), "203.0.113.10")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := st.Apps["shop"]; !ok || !strings.Contains(srv.Read("etc/neo/state.json"), "shop") {
			t.Error("existing app was forgotten")
		}
	})
	t.Run("refuses to replace unreadable state", func(t *testing.T) {
		srv := sshtest.New(t)
		srv.Write("etc/neo/state.json", `{"apps": {"shop`)
		if _, err := LoadOrInit(srv.Connect("deploy"), "203.0.113.10"); err == nil {
			t.Error("expected an error")
		}
		if got := srv.Read("etc/neo/state.json"); got != `{"apps": {"shop` {
			t.Errorf("state was overwritten: %q", got)
		}
	})
}
