package main

import (
	"net"
	"syscall"
	"unsafe"
)

// Android does not let apps list interfaces the way the net package does, but
// still answers the older SIOCGIFCONF request, which returns IPv4 addresses.
func interfaceIPs() (ips []net.IP) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0)
	if err != nil {
		return nil
	}
	defer syscall.Close(fd)
	const entry = 40 // struct ifreq on 64-bit: a 16-byte name, then the address
	var buf [64 * entry]byte
	conf := struct {
		len int32
		buf unsafe.Pointer
	}{int32(len(buf)), unsafe.Pointer(&buf[0])}
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.SIOCGIFCONF, uintptr(unsafe.Pointer(&conf))); e != 0 {
		return nil
	}
	for b := buf[:conf.len]; len(b) >= entry; b = b[entry:] {
		ips = append(ips, net.IPv4(b[20], b[21], b[22], b[23]))
	}
	return ips
}
