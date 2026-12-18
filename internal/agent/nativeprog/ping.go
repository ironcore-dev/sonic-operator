// SPDX-License-Identifier: Apache-2.0

package nativeprog

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// PingRequest is `ping -4|-6 -n -c 1 -W SECONDS -I DEVICE ADDRESS`: one echo
// request out of Device, answered by Address within Timeout.
type PingRequest struct {
	Device  string
	Address netip.Addr
	Timeout time.Duration
}

func parsePing(args []string) (runFunc, bool) {
	opts, rest, ok := splitOptions(args, "-c", "-W", "-I")
	if !ok || len(rest) < 2 {
		return nil, false
	}
	var v6 bool
	for _, a := range rest[:len(rest)-1] {
		switch a {
		case "-4":
		case "-6":
			v6 = true
		case "-n":
		default:
			return nil, false
		}
	}
	addr, err := netip.ParseAddr(rest[len(rest)-1])
	if err != nil || addr.Is6() != v6 || addr.Zone() != "" {
		return nil, false
	}
	if len(opts["-c"]) != 1 || opts["-c"][0] != "1" || len(opts["-W"]) != 1 || len(opts["-I"]) != 1 {
		return nil, false
	}
	seconds, err := strconv.Atoi(opts["-W"][0])
	if err != nil || seconds < 1 || seconds > 60 {
		return nil, false
	}
	req := PingRequest{Device: opts["-I"][0], Address: addr, Timeout: time.Duration(seconds) * time.Second}
	return func(ctx context.Context, env Env, _ io.Writer) error {
		if err := env.Ping(ctx, req); err != nil {
			// ping exits 1 when no reply came.
			return errors.Join(&ExitError{Code: 1}, err)
		}
		return nil
	}, true
}

// icmpEcho sends one ICMP echo request out of req.Device and waits for the
// reply from req.Address. It uses an unprivileged ICMP datagram socket
// where net.ipv4.ping_group_range allows one, and a raw socket (CAP_NET_RAW,
// a Docker default) otherwise. SO_BINDTODEVICE pins the device, as ping -I.
//
//nolint:gocyclo // One socket, one request, one reply loop.
func icmpEcho(ctx context.Context, req PingRequest) error {
	domain, proto, request, reply := unix.AF_INET, unix.IPPROTO_ICMP, byte(8), byte(0)
	if req.Address.Is6() {
		domain, proto, request, reply = unix.AF_INET6, unix.IPPROTO_ICMPV6, 128, 129
	}
	raw := false
	fd, err := unix.Socket(domain, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, proto)
	if err != nil {
		raw = true
		fd, err = unix.Socket(domain, unix.SOCK_RAW|unix.SOCK_CLOEXEC, proto)
		if err != nil {
			return fmt.Errorf("ICMP socket: %w", err)
		}
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.SetsockoptString(fd, unix.SOL_SOCKET, unix.SO_BINDTODEVICE, req.Device); err != nil {
		return fmt.Errorf("bind ICMP socket to %s: %w", req.Device, err)
	}
	var to unix.Sockaddr
	if req.Address.Is4() {
		to = &unix.SockaddrInet4{Addr: req.Address.As4()}
	} else {
		sa := &unix.SockaddrInet6{Addr: req.Address.As16()}
		if req.Address.IsLinkLocalUnicast() {
			iface, err := net.InterfaceByName(req.Device)
			if err != nil {
				return fmt.Errorf("device %s: %w", req.Device, err)
			}
			sa.ZoneId = uint32(iface.Index)
		}
		to = sa
	}
	payload := make([]byte, 16)
	if _, err := rand.Read(payload); err != nil {
		return err
	}
	idBytes := make([]byte, 2)
	if _, err := rand.Read(idBytes); err != nil {
		return err
	}
	id := binary.BigEndian.Uint16(idBytes)
	const seq = 1
	packet := make([]byte, 8+len(payload))
	packet[0] = request
	binary.BigEndian.PutUint16(packet[4:], id)
	binary.BigEndian.PutUint16(packet[6:], seq)
	copy(packet[8:], payload)
	if req.Address.Is4() {
		// The kernel computes the ICMPv6 checksum and that of a datagram
		// socket; a raw ICMP (v4) socket sends what it is given.
		binary.BigEndian.PutUint16(packet[2:], checksum(packet))
	}
	deadline := time.Now().Add(req.Timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := unix.Sendto(fd, packet, 0, to); err != nil {
		return fmt.Errorf("ICMP echo to %s: %w", req.Address, err)
	}
	buf := make([]byte, 1500)
	for {
		left := time.Until(deadline)
		if left <= 0 || ctx.Err() != nil {
			return fmt.Errorf("no ICMP echo reply from %s", req.Address)
		}
		tv := unix.NsecToTimeval(left.Nanoseconds())
		if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
			return err
		}
		n, from, err := unix.Recvfrom(fd, buf, 0)
		if err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
				continue
			}
			return fmt.Errorf("ICMP echo reply: %w", err)
		}
		msg := buf[:n]
		if raw && req.Address.Is4() {
			if len(msg) < 20 || int(msg[0]&0x0f)*4 > len(msg) {
				continue
			}
			msg = msg[int(msg[0]&0x0f)*4:]
		}
		if len(msg) < 8 || msg[0] != reply || msg[1] != 0 || binary.BigEndian.Uint16(msg[6:]) != seq || !bytes.Equal(msg[8:], payload) {
			continue
		}
		// A datagram socket sees only the replies to its own identifier.
		if raw && binary.BigEndian.Uint16(msg[4:]) != id {
			continue
		}
		if sourceOf(from) != req.Address {
			continue
		}
		return nil
	}
}

func sourceOf(sa unix.Sockaddr) netip.Addr {
	switch a := sa.(type) {
	case *unix.SockaddrInet4:
		return netip.AddrFrom4(a.Addr)
	case *unix.SockaddrInet6:
		return netip.AddrFrom16(a.Addr)
	}
	return netip.Addr{}
}

func checksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}
