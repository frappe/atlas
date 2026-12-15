package platform

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	godbus "github.com/godbus/dbus/v5"
)

func TestIsUnitNotLoaded(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"dbus no such unit", godbus.Error{Name: errorNoSuchUnit}, true},
		{"wrapped dbus no such unit", fmt.Errorf("reset VM unit: %w", godbus.Error{Name: errorNoSuchUnit}), true},
		{"message substring", errors.New("Unit metal-vm@VM-00015.service not loaded."), true},
		{"unrelated dbus error", godbus.Error{Name: "org.freedesktop.systemd1.JobFailed"}, false},
		{"unrelated error", errors.New("connection refused"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUnitNotLoaded(tc.err); got != tc.want {
				t.Fatalf("isUnitNotLoaded(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestCPUQuotaMicrosecondsPerSecond(t *testing.T) {
	for cpuMillicores, want := range map[int]uint64{500: 500_000, 1500: 1_500_000} {
		if got := cpuQuotaMicrosecondsPerSecond(cpuMillicores); got != want {
			t.Errorf("CPU quota for %d millicores = %d, want %d", cpuMillicores, got, want)
		}
	}
}

// TestCPUMaskMatchesSystemd checks that a CPU pin uses systemd's byte order, bit N%8 of byte N/8 for
// CPU N, with the values that systemd 255 accepted and reported on a host; and that an empty mask
// removes the pin.
func TestCPUMaskMatchesSystemd(t *testing.T) {
	for _, testCase := range []struct {
		cpus []int
		mask []byte
	}{
		{[]int{2, 3}, []byte{12}},
		{[]int{8, 9}, []byte{0, 3}},
		{[]int{0, 10}, []byte{1, 4}},
		{nil, []byte{}},
	} {
		if got := cpuMask(testCase.cpus); !slices.Equal(got, testCase.mask) {
			t.Errorf("cpuMask(%v) = %v, want %v", testCase.cpus, got, testCase.mask)
		}
		if got := cpusOfMask(testCase.mask); !slices.Equal(got, testCase.cpus) {
			t.Errorf("cpusOfMask(%v) = %v, want %v", testCase.mask, got, testCase.cpus)
		}
	}

	// systemd reports a set pin as 8 bytes.
	if got := cpusOfMask([]byte{1, 4, 0, 0, 0, 0, 0, 0}); !slices.Equal(got, []int{0, 10}) {
		t.Errorf("cpusOfMask of an 8-byte mask = %v, want [0 10]", got)
	}
}
