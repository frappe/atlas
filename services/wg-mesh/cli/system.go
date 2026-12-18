package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// The host route for VM destinations. It leads into the host veth, whose hook tunnels the host's own traffic.
const meshRoutePrefix = "fdaa::/16"

// The host veth pair. The route enters hostVethName, and the hook runs on tunnelVethName ingress.
const (
	hostVethName       = "mesh-host"
	tunnelVethName     = "mesh-tunnel"
	hostGatewayAddress = "fe80::1"
)

// readHostConfig reads the host configuration from its interfaces.
func readHostConfig(uplinkName, wireGuardName string) (hostConfig, error) {
	uplink, err := net.InterfaceByName(uplinkName)
	if err != nil {
		return hostConfig{}, err
	}

	wireGuard, err := net.InterfaceByName(wireGuardName)
	if err != nil {
		return hostConfig{}, err
	}

	public := publicInterface(uplink)
	if len(uplink.HardwareAddr) != 6 || len(public.HardwareAddr) != 6 {
		return hostConfig{}, fmt.Errorf("%s or %s has no Ethernet MAC address", uplink.Name, public.Name)
	}

	uplinkIPv4, err := interfaceAddress(uplink, "IPv4", func(address netip.Addr) bool { return address.Is4() })
	if err != nil {
		return hostConfig{}, err
	}

	// The kernel sends its neighbour solicitations from this address. Link-local is enough.
	uplinkIPv6, err := interfaceAddress(uplink, "IPv6", func(address netip.Addr) bool { return address.Is6() })
	if err != nil {
		return hostConfig{}, err
	}

	wireGuardIPv6, err := interfaceAddress(wireGuard, "global IPv6", func(address netip.Addr) bool {
		return address.Is6() && !address.IsLinkLocalUnicast()
	})
	if err != nil {
		return hostConfig{}, err
	}

	return hostConfig{
		UplinkIfIndex: uint32(uplink.Index),
		PublicIfIndex: uint32(public.Index),
		UplinkIPv4:    uplinkIPv4.As4(),
		UplinkIPv6:    uplinkIPv6.As16(),
		WireGuardIPv6: wireGuardIPv6.As16(),
		UplinkMAC:     [6]byte(uplink.HardwareAddr),
		PublicMAC:     [6]byte(public.HardwareAddr),
	}, nil
}

// publicInterface returns the interface of the IPv4 default route, or the uplink when there is none.
func publicInterface(uplink *net.Interface) *net.Interface {
	output, err := commandOutput("ip", "-4", "-o", "route", "show", "default")
	if err != nil {
		return uplink
	}

	public, err := net.InterfaceByName(fieldAfter(strings.Fields(output), "dev"))
	if err != nil {
		return uplink
	}

	return public
}

func interfaceAddress(device *net.Interface, kind string, match func(netip.Addr) bool) (netip.Addr, error) {
	addresses, err := device.Addrs()
	if err != nil {
		return netip.Addr{}, err
	}

	for _, address := range addresses {
		if prefix, err := netip.ParsePrefix(address.String()); err == nil && match(prefix.Addr().Unmap()) {
			return prefix.Addr().Unmap(), nil
		}
	}

	return netip.Addr{}, fmt.Errorf("%s has no %s address", device.Name, kind)
}

// interfaceWithAddress names the interface that holds an address, or returns "".
func interfaceWithAddress(target [16]byte) string {
	interfaces, _ := net.Interfaces()
	for _, device := range interfaces {
		if _, err := interfaceAddress(&device, "", func(address netip.Addr) bool { return address.As16() == target }); err == nil {
			return device.Name
		}
	}

	return ""
}

func deviceName(ifindex uint32) string {
	device, err := net.InterfaceByIndex(int(ifindex))
	if err != nil {
		return fmt.Sprintf("ifindex:%d", ifindex)
	}

	return device.Name
}

func parseMeshAddress(text string) ([16]byte, error) {
	address, err := netip.ParseAddr(text)
	if err != nil || !address.Is6() || !netip.MustParsePrefix(meshRoutePrefix).Contains(address) {
		return [16]byte{}, fmt.Errorf("%q is not an address in %s", text, meshRoutePrefix)
	}

	return address.As16(), nil
}

// attachHook attaches a pinned program to one direction of an interface.
func attachHook(interfaceName, program, direction string) error {
	path, err := programPath(program)
	if err != nil {
		return err
	}
	return attachProgram(interfaceName, path, direction)
}

func attachProgram(interfaceName, path, direction string) error {
	return attachPrograms([]programAttachment{{interfaceName: interfaceName, direction: direction, path: path}})
}

type programAttachment struct {
	interfaceName string
	direction     string
	path          string
}

// attachPrograms attaches pinned programs in a tc batch.
func attachPrograms(attachments []programAttachment) error {
	lines := make([]string, 0, 2*len(attachments))
	for _, attachment := range attachments {
		lines = append(lines,
			"qdisc add dev "+attachment.interfaceName+" clsact",
			"filter replace dev "+attachment.interfaceName+" "+attachment.direction+" prio 10 handle 1 bpf direct-action object-pinned "+attachment.path)
	}

	_, failures, err := runTCBatch(lines)
	if err != nil {
		return err
	}

	return attachFailures(attachments, failures)
}

// attachFailures reports the failed filter lines of an attach batch. clsact may exist already, so its line does not count.
func attachFailures(attachments []programAttachment, failures map[int]string) error {
	var attachErrors []error
	for index, attachment := range attachments {
		if message, failed := failures[2*index+2]; failed {
			attachErrors = append(attachErrors, fmt.Errorf("attach %s to %s %s: %s", attachment.path, attachment.interfaceName, attachment.direction, message))
		}
	}

	return errors.Join(attachErrors...)
}

func detachHook(interfaceName, direction string) error {
	return ignoreMissing(runCommand("tc", "filter", "del", "dev", interfaceName, direction, "prio", "10", "handle", "1", "bpf"))
}

func isHookAttached(interfaceName, direction string) bool {
	hooks := []programHook{{interfaceName: interfaceName, direction: direction}}

	return markAttachedHooks(hooks) == nil && hooks[0].wasAttached
}

// markAttachedHooks sets wasAttached on each hook that has the mesh filter, in one tc batch.
func markAttachedHooks(hooks []programHook) error {
	lines := make([]string, len(hooks))
	for index, hook := range hooks {
		lines[index] = "filter show dev " + hook.interfaceName + " " + hook.direction
	}

	output, failures, err := runTCBatch(lines, "-json")
	if err != nil {
		return err
	}

	return readAttachedHooks(hooks, output, failures)
}

// readAttachedHooks reads the JSON array that tc prints for each show line that did not fail.
func readAttachedHooks(hooks []programHook, output string, failures map[int]string) error {
	decoder := json.NewDecoder(strings.NewReader(output))
	for index, hook := range hooks {
		// A missing interface has no hook and prints no array. Other failures can print one.
		if message, failed := failures[index+1]; failed {
			if !strings.HasPrefix(message, "Cannot find device") {
				return fmt.Errorf("show the tc filters of %s %s: %s", hook.interfaceName, hook.direction, message)
			}
			continue
		}

		var filters []struct {
			Options struct {
				Handle json.RawMessage `json:"handle"`
			} `json:"options"`
		}
		if err := decoder.Decode(&filters); err != nil {
			return fmt.Errorf("read the tc filters of %s %s: %w", hook.interfaceName, hook.direction, err)
		}

		// cls_bpf prints its handle as a hex string.
		for _, filter := range filters {
			if string(filter.Options.Handle) == `"0x1"` {
				hooks[index].wasAttached = true
			}
		}
	}

	return nil
}

// tcBatchLines bounds one tc process, which keeps a descriptor open for each program it attaches.
const tcBatchLines = 512

// runTCBatch runs tc in few processes, because each tc start reads every host link. It returns the message of each failed line by number.
func runTCBatch(lines []string, options ...string) (string, map[int]string, error) {
	// tc stops the whole batch on these characters without a failed line number.
	for _, line := range lines {
		if strings.ContainsAny(line, "\"'#\\") {
			return "", nil, fmt.Errorf("tc -batch cannot take %q", line)
		}
	}

	var output strings.Builder
	failures := make(map[int]string)
	for start := 0; start < len(lines); start += tcBatchLines {
		chunkOutput, chunkFailures, err := runTCProcess(lines[start:min(start+tcBatchLines, len(lines))], options)
		if err != nil {
			return "", nil, err
		}

		output.WriteString(chunkOutput)
		for number, message := range chunkFailures {
			failures[start+number] = message
		}
	}

	return output.String(), failures, nil
}

func runTCProcess(lines []string, options []string) (string, map[int]string, error) {
	command := exec.Command("tc", append(options, "-force", "-batch", "-")...)
	command.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	var output, errorOutput strings.Builder
	command.Stdout, command.Stderr = &output, &errorOutput
	runError := command.Run()

	failures := readTCBatchFailures(errorOutput.String())

	// Exit 1 with failed lines is a finished batch. Anything else stopped it early.
	var exitError *exec.ExitError
	if runError != nil && !(errors.As(runError, &exitError) && exitError.ExitCode() == 1 && len(failures) > 0) {
		return "", nil, fmt.Errorf("tc -batch: %w: %s", runError, strings.TrimSpace(errorOutput.String()))
	}

	return output.String(), failures, nil
}

// readTCBatchFailures maps each "Command failed -:N" line to the messages tc printed before it.
func readTCBatchFailures(errorOutput string) map[int]string {
	failures := make(map[int]string)
	var messages []string
	for line := range strings.Lines(errorOutput) {
		line = strings.TrimSpace(line)
		text, found := strings.CutPrefix(line, "Command failed -:")
		number, err := strconv.Atoi(text)
		if !found || err != nil {
			messages = append(messages, line)
			continue
		}

		failures[number] = strings.Join(messages, "; ")
		messages = nil
	}

	return failures
}

// ignoreMissing hides the error of deleting something that is already gone.
func ignoreMissing(err error) error {
	if err == nil {
		return nil
	}

	message := strings.ToLower(err.Error())
	// iproute2 reports a missing route as "No such process".
	if strings.Contains(message, "no such file or directory") || strings.Contains(message, "cannot find") || strings.Contains(message, "not found") || strings.Contains(message, "no such process") {
		return nil
	}

	return err
}

// lockFile takes an exclusive lock that the kernel releases when the process exits.
func lockFile(path string, wait bool) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}

	operation := syscall.LOCK_EX
	if !wait {
		operation |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(file.Fd()), operation); err != nil {
		file.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}

	return func() { file.Close() }, nil
}

func runCommand(name string, arguments ...string) error {
	_, err := commandOutput(name, arguments...)

	return err
}

func commandOutput(name string, arguments ...string) (string, error) {
	output, err := exec.Command(name, arguments...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", name, strings.Join(arguments, " "), err, strings.TrimSpace(string(output)))
	}

	return string(output), nil
}

func fieldAfter(fields []string, name string) string {
	for index, field := range fields {
		if field == name && index+1 < len(fields) {
			return fields[index+1]
		}
	}

	return ""
}
