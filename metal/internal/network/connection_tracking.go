package network

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"syscall"

	"golang.org/x/sys/unix"
)

// Values of linux/netfilter/nfnetlink_conntrack.h that golang.org/x/sys/unix does not define.
const (
	conntrackGet    = 1<<8 | 1 // NFNL_SUBSYS_CTNETLINK, IPCTNL_MSG_CT_GET
	conntrackDelete = 1<<8 | 2 // NFNL_SUBSYS_CTNETLINK, IPCTNL_MSG_CT_DELETE

	conntrackTupleOriginal   = 1  // CTA_TUPLE_ORIG
	conntrackTupleReply      = 2  // CTA_TUPLE_REPLY
	conntrackID              = 12 // CTA_ID
	conntrackTupleIP         = 1  // CTA_TUPLE_IP
	conntrackDestinationIPv4 = 2  // CTA_IP_V4_DST
	conntrackDestinationIPv6 = 4  // CTA_IP_V6_DST

	conntrackHeaderSize = 4 // struct nfgenmsg
)

// deleteTrackedConnections forgets each connection that host NAT maps to or from a public address.
// NAT rules apply only to the first packet of a connection, so an open connection keeps the address after its rules are gone.
func deleteTrackedConnections(ctx context.Context, publicAddress string) error {
	address, err := netip.ParseAddr(publicAddress)
	if err != nil {
		return fmt.Errorf("parse the public address: %w", err)
	}
	socket, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_NETFILTER)
	if err != nil {
		return fmt.Errorf("open the conntrack socket: %w", err)
	}
	defer unix.Close(socket)
	// receiveConntrackAnswers checks its context after each timeout.
	if err := unix.SetsockoptTimeval(socket, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 1}); err != nil {
		return fmt.Errorf("set the conntrack socket timeout: %w", err)
	}

	connections, err := listTrackedConnections(ctx, socket, address)
	if err != nil {
		return fmt.Errorf("list the connections of %s: %w", address, err)
	}
	for _, connection := range connections {
		err := requestConntrack(ctx, socket, conntrackDelete, unix.NLM_F_ACK, address, connection, nil)
		// The connection can end after the list.
		if err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("delete a connection of %s: %w", address, err)
		}
	}
	return nil
}

// listTrackedConnections returns the attributes that identify each connection of the address.
// The ID keeps a delete away from a later connection with the same tuple.
// Inbound connections have it as their original destination, and outbound ones get their replies on it.
// It does not use the kernel filter (CTA_FILTER), which selects the wrong IPv6 connections.
func listTrackedConnections(ctx context.Context, socket int, address netip.Addr) ([][]byte, error) {
	var connections [][]byte
	err := requestConntrack(ctx, socket, conntrackGet, unix.NLM_F_DUMP, address, nil, func(connection []byte) {
		original := findAttribute(connection, conntrackTupleOriginal)
		reply := findAttribute(connection, conntrackTupleReply)
		if hasDestination(original, address) || hasDestination(reply, address) {
			connections = append(connections, append(
				netlinkAttribute(unix.NLA_F_NESTED|conntrackTupleOriginal, original),
				netlinkAttribute(conntrackID, findAttribute(connection, conntrackID))...))
		}
	})
	return connections, err
}

func hasDestination(tuple []byte, address netip.Addr) bool {
	destination := uint16(conntrackDestinationIPv4)
	if address.Is6() {
		destination = conntrackDestinationIPv6
	}
	return bytes.Equal(findAttribute(findAttribute(tuple, conntrackTupleIP), destination), address.AsSlice())
}

// requestConntrack sends one request for the address family and calls visit with the attributes of each listed connection.
func requestConntrack(ctx context.Context, socket int, messageType, flags uint16, address netip.Addr, attributes []byte, visit func([]byte)) error {
	message := conntrackMessage(messageType, flags, address, attributes)
	if err := unix.Sendto(socket, message, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return err
	}

	buffer := make([]byte, 1<<16)
	for {
		answers, err := receiveConntrackAnswers(ctx, socket, buffer)
		if err != nil {
			return err
		}
		if isComplete, err := readConntrackAnswers(answers, visit); isComplete || err != nil {
			return err
		}
	}
}

// receiveConntrackAnswers waits for the next answers. The socket timeout ends each wait, so it can check the context.
func receiveConntrackAnswers(ctx context.Context, socket int, buffer []byte) ([]syscall.NetlinkMessage, error) {
	for ctx.Err() == nil {
		length, _, err := unix.Recvfrom(socket, buffer, 0)
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return syscall.ParseNetlinkMessage(buffer[:length])
	}
	return nil, ctx.Err()
}

func conntrackMessage(messageType, flags uint16, address netip.Addr, attributes []byte) []byte {
	family := byte(unix.AF_INET)
	if address.Is6() {
		family = unix.AF_INET6
	}

	message := binary.NativeEndian.AppendUint32(nil, uint32(unix.SizeofNlMsghdr+conntrackHeaderSize+len(attributes)))
	message = binary.NativeEndian.AppendUint16(message, messageType)
	message = binary.NativeEndian.AppendUint16(message, unix.NLM_F_REQUEST|flags)
	message = append(message, make([]byte, 8)...) // Sequence and port
	message = append(message, family, unix.NFNETLINK_V0, 0, 0)
	return append(message, attributes...)
}

// readConntrackAnswers reports whether the kernel finished the request.
func readConntrackAnswers(answers []syscall.NetlinkMessage, visit func([]byte)) (bool, error) {
	for _, answer := range answers {
		switch answer.Header.Type {
		case unix.NLMSG_DONE:
			return true, nil
		case unix.NLMSG_ERROR:
			if code := int32(binary.NativeEndian.Uint32(answer.Data)); code != 0 {
				return true, unix.Errno(-code)
			}
			return true, nil
		default:
			visit(answer.Data[conntrackHeaderSize:])
		}
	}
	return false, nil
}

// findAttribute returns the payload of one netlink attribute, or nil.
func findAttribute(attributes []byte, attributeType uint16) []byte {
	for len(attributes) >= unix.SizeofNlAttr {
		length := int(binary.NativeEndian.Uint16(attributes))
		if length < unix.SizeofNlAttr || length > len(attributes) {
			return nil
		}
		if binary.NativeEndian.Uint16(attributes[2:])&^(unix.NLA_F_NESTED|unix.NLA_F_NET_BYTEORDER) == attributeType {
			return attributes[unix.SizeofNlAttr:length]
		}
		aligned := (length + unix.NLA_ALIGNTO - 1) &^ (unix.NLA_ALIGNTO - 1)
		attributes = attributes[min(aligned, len(attributes)):]
	}
	return nil
}

// netlinkAttribute encodes one attribute. Each payload here is already aligned to 4 bytes.
func netlinkAttribute(attributeType uint16, payload []byte) []byte {
	attribute := binary.NativeEndian.AppendUint16(nil, uint16(unix.SizeofNlAttr+len(payload)))
	attribute = binary.NativeEndian.AppendUint16(attribute, attributeType)
	return append(attribute, payload...)
}
