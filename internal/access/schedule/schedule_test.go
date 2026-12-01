// SPDX-License-Identifier: Apache-2.0

package schedule

import (
	"errors"
	"os"
	"runtime"
	"testing"

	v1 "github.com/spectrum-labs-tech/hospitium-protocol/v1"

	"github.com/spectrum-labs-tech/hospitium-agent/internal/state"
)

func TestSaveRefusesALowerVersion(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		stored      int64 // 0: nothing stored
		offered     int64
		controller  int64
		wantErr     error
		wantVersion int64
	}{
		{"first schedule", 0, 3, 7, nil, 3},
		{"newer replaces", 3, 4, 7, nil, 4},
		{"same version is kept", 3, 3, 7, nil, 3},
		{"older is refused", 5, 4, 7, ErrOlder, 5},
		{"another controller is refused", 3, 9, 8, ErrWrongController, 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := Store{Dir: state.Dir(t.TempDir())}
			if c.stored != 0 {
				if _, err := s.Save(v1.AccessSchedule{ControllerID: 7, Version: c.stored}, 7); err != nil {
					t.Fatal(err)
				}
			}
			_, err := s.Save(v1.AccessSchedule{ControllerID: 7, Version: c.offered}, c.controller)
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("err = %v, want %v", err, c.wantErr)
			}
			got, err := s.Version()
			if err != nil {
				t.Fatal(err)
			}
			want := c.wantVersion
			if c.stored == 0 && c.wantErr != nil {
				want = 0
			}
			if got != want {
				t.Fatalf("stored version %d, want %d", got, want)
			}
		})
	}
}

func TestStoreRoundTripsAndForgets(t *testing.T) {
	t.Parallel()
	s := Store{Dir: state.Dir(t.TempDir())}
	if cur, err := s.Load(); err != nil || cur != nil {
		t.Fatalf("empty store: %v %v", cur, err)
	}
	in := v1.AccessSchedule{ControllerID: 1, Version: 2, Stays: []v1.AccessStay{{StayID: 9, Code: "482913"}}}
	if _, err := s.Save(in, 1); err != nil {
		t.Fatal(err)
	}
	out, err := s.Load()
	if err != nil || out == nil || out.Stays[0].Code != "482913" {
		t.Fatalf("load: %+v %v", out, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(s.Dir.Path(File))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("the schedule holds door codes and must be readable by the service only: %v %v", fi.Mode(), err)
		}
	}
	if err := s.Forget(); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Version(); v != 0 {
		t.Fatalf("version after forget = %d", v)
	}
}
