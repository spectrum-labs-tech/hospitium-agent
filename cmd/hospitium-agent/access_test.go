// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseAccessFlags(t *testing.T) {
	t.Parallel()
	ok := []string{"--server", "https://hospitium.example", "--state-dir", "/var/lib/hospitium-access",
		"--ha-url", "ws://10.0.50.2:8123/api/websocket", "--ha-token-file", "/etc/hospitium-access/ha-token"}
	with := func(kv ...string) []string {
		out := append([]string(nil), ok...)
		for i := 0; i < len(kv); i += 2 {
			for j := range out {
				if out[j] == kv[i] {
					out[j+1] = kv[i+1]
				}
			}
		}
		return out
	}
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"valid", ok, ""},
		{"no Home Assistant URL", with("--ha-url", ""), "--ha-url"},
		{"Home Assistant over http", with("--ha-url", "http://10.0.50.2:8123"), "ws://"},
		{"plain-HTTP control plane", with("--server", "http://hospitium.example"), "non-HTTPS"},
		{"the TV agent's state directory", with("--state-dir", defaultStateDir()), "TV agent"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseAccessFlags(c.args)
			if c.wantErr == "" && err != nil || c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
		})
	}
}

func TestReadTokenNeverShowsIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "ha-token")
	if err := os.WriteFile(p, []byte("  abc.def.ghi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tok, err := readToken(p); err != nil || tok != "abc.def.ghi" {
		t.Fatalf("got %q %v", tok, err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readToken(empty); err == nil {
		t.Fatal("an empty token file must be refused")
	}
	if _, err := readToken(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("a missing token file must be refused")
	}
}
