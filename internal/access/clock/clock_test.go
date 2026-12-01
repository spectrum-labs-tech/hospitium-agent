// SPDX-License-Identifier: Apache-2.0

package clock

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestJudge(t *testing.T) {
	t.Parallel()
	now := time.Date(2027, 1, 8, 12, 0, 0, 0, time.UTC)
	hour := time.Hour
	cases := []struct {
		name string
		f    Facts
		want bool
	}{
		{"synchronized since boot", Facts{Now: now, Synchronized: SyncYes}, true},
		{"synchronized wins over an older floor", Facts{Now: now, Synchronized: SyncYes, LastSaved: now.Add(hour)}, true},
		{"no sync, no hardware clock", Facts{Now: now, Synchronized: SyncNo}, false},
		{"unknown sync, no hardware clock (not Linux)", Facts{Now: now}, false},
		{"hardware clock, nothing seen yet", Facts{Now: now, HardwareRTC: true}, true},
		{"hardware clock after last save and schedule", Facts{Now: now, HardwareRTC: true, LastSaved: now.Add(-hour), ScheduleServerTime: now.Add(-2 * hour)}, true},
		{"hardware clock before last save", Facts{Now: now, HardwareRTC: true, LastSaved: now.Add(hour)}, false},
		{"hardware clock before the schedule's server time", Facts{Now: now, HardwareRTC: true, ScheduleServerTime: now.Add(hour)}, false},
		{"hardware clock a little behind (within tolerance)", Facts{Now: now, HardwareRTC: true, ScheduleServerTime: now.Add(time.Minute)}, true},
		{"hardware clock far ahead of a fresh answer", Facts{Now: now, HardwareRTC: true, FreshServerTime: now.Add(-hour)}, false},
		{"hardware clock agrees with a fresh answer", Facts{Now: now, HardwareRTC: true, FreshServerTime: now.Add(-time.Second)}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			v := Judge(c.f)
			if v.Trusted != c.want {
				t.Fatalf("trusted = %v (%s), want %v", v.Trusted, v.Reason, c.want)
			}
			if v.Reason == "" {
				t.Fatal("a verdict always says why")
			}
		})
	}
}

func TestSystemReadsLinuxFacts(t *testing.T) {
	t.Parallel()
	touch := func(t *testing.T, root, p string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name     string
		files    []string
		wantSync Sync
		wantRTC  bool
	}{
		{"timesyncd synchronized, with rtc", []string{"run/systemd/timesync/synchronized", "sys/class/rtc/rtc0"}, SyncYes, true},
		{"nothing known (a bare board)", nil, SyncUnknown, false},
		{"rtc only", []string{"sys/class/rtc/rtc0"}, SyncUnknown, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, f := range c.files {
				touch(t, root, f)
			}
			s := System{Root: root}
			if got := s.Synchronized(context.Background()); got != c.wantSync {
				t.Errorf("sync = %v, want %v", got, c.wantSync)
			}
			if got := s.HasHardwareClock(context.Background()); got != c.wantRTC {
				t.Errorf("rtc = %v, want %v", got, c.wantRTC)
			}
		})
	}
}

func TestParseNTPSynchronized(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]Sync{"yes\n": SyncYes, "no\n": SyncNo, "": SyncUnknown, "maybe": SyncUnknown} {
		if got := parseNTPSynchronized(in); got != want {
			t.Errorf("%q: got %v, want %v", in, got, want)
		}
	}
}
