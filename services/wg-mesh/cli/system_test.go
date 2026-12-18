package main

import (
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"
)

func TestIgnoreMissingAcceptsAnAlreadyDeletedRoute(t *testing.T) {
	missingRoute := errors.New("ip -6 route del fdaa::/16 dev atlas-mesh: exit status 2: RTNETLINK answers: No such process")
	if err := ignoreMissing(missingRoute); err != nil {
		t.Fatalf("ignoreMissing kept %v", err)
	}

	permissionDenied := errors.New("ip -6 route del fdaa::/16 dev eth0: exit status 2: RTNETLINK answers: Operation not permitted")
	if err := ignoreMissing(permissionDenied); err == nil {
		t.Fatal("ignoreMissing hid a real failure")
	}
}

func TestReadAttachedHooksSkipsTheArrayOfAFailedLine(t *testing.T) {
	// Output of tc -json -force -batch on a host, where the second interface does not exist.
	output := `[{"protocol":"all","pref":10,"kind":"bpf","chain":0},{"protocol":"all","pref":10,"kind":"bpf","chain":0,"options":{"handle":"0x1","bpf_name":"handle_vm_packet:[*fsobj]","direct-action":true}}]
[]
`
	errorOutput := "Cannot find device \"vh-gone\"\nCommand failed -:2\n"
	hooks := []programHook{
		{interfaceName: "vh-100000", direction: "ingress"},
		{interfaceName: "vh-gone", direction: "ingress"},
		{interfaceName: "bond0.2", direction: "egress"},
	}

	failures := readTCBatchFailures(errorOutput)
	if failures[2] != `Cannot find device "vh-gone"` || len(failures) != 1 {
		t.Fatalf("readTCBatchFailures returned %v", failures)
	}
	if err := readAttachedHooks(hooks, output, failures); err != nil {
		t.Fatal(err)
	}
	if !hooks[0].wasAttached || hooks[1].wasAttached || hooks[2].wasAttached {
		t.Fatalf("readAttachedHooks marked %+v", hooks)
	}
}

func TestReadAttachedHooksFailsWhenAnArrayIsMissing(t *testing.T) {
	hooks := []programHook{{interfaceName: "vh-1", direction: "ingress"}, {interfaceName: "vh-2", direction: "ingress"}}
	if err := readAttachedHooks(hooks, "[]\n", map[int]string{}); err == nil {
		t.Fatal("readAttachedHooks accepted output with one array for two lines")
	}
}

func TestReadAttachedHooksFailsOnAnInterruptedDump(t *testing.T) {
	// tc prints the array of an interrupted dump and still fails the line.
	hooks := []programHook{{interfaceName: "vh-1", direction: "ingress"}, {interfaceName: "vh-2", direction: "ingress"}}
	failures := readTCBatchFailures("Dump terminated\nCommand failed -:1\n")
	if err := readAttachedHooks(hooks, "[]\n[]\n", failures); err == nil {
		t.Fatal("readAttachedHooks accepted a failed dump")
	}
}

func TestAttachFailuresCountsOnlyFilterLines(t *testing.T) {
	attachments := []programAttachment{
		{interfaceName: "vh-1", direction: "ingress", path: "/sys/fs/bpf/vm"},
		{interfaceName: "vh-2", direction: "ingress", path: "/sys/fs/bpf/vm"},
	}

	// Line 1 and 3 add clsact, which exists already. Line 4 attaches to vh-2.
	err := attachFailures(attachments, map[int]string{1: "Exclusivity flag on", 3: "Exclusivity flag on", 4: "No such file or directory"})
	if err == nil || !strings.Contains(err.Error(), "vh-2") || strings.Contains(err.Error(), "vh-1") {
		t.Fatalf("attachFailures returned %v", err)
	}

	if err := attachFailures(attachments, map[int]string{1: "Exclusivity flag on"}); err != nil {
		t.Fatalf("attachFailures failed on an existing clsact: %v", err)
	}
}

func TestRunTCBatchNumbersFailedLinesAcrossProcesses(t *testing.T) {
	if _, err := exec.LookPath("tc"); err != nil {
		t.Skip("tc is not installed")
	}

	// Filter dumps need no privileges. The missing device sits in the third tc process.
	lines := make([]string, 2*tcBatchLines+10)
	for index := range lines {
		lines[index] = "filter show dev lo ingress"
	}
	lines[2*tcBatchLines+4] = "filter show dev missing0 ingress"

	output, failures, err := runTCBatch(lines, "-json")
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 1 || !strings.HasPrefix(failures[2*tcBatchLines+5], "Cannot find device") {
		t.Fatalf("runTCBatch returned failures %v", failures)
	}
	// Count the arrays, not their content, so filters on lo do not matter.
	decoder := json.NewDecoder(strings.NewReader(output))
	arrays := 0
	for decoder.More() {
		var filters []json.RawMessage
		if err := decoder.Decode(&filters); err != nil {
			t.Fatal(err)
		}
		arrays++
	}
	if arrays != len(lines)-1 {
		t.Fatalf("runTCBatch printed %d arrays for %d successful lines", arrays, len(lines)-1)
	}
}
