//go:build linux

package runtime

import (
	"fmt"
	goruntime "runtime"
	"syscall"
	"unsafe"
)

const (
	siocGIFFLAGS = 0x8913
	siocSIFFLAGS = 0x8914
	iffUpRunning = 0x41

	prCapBsetDrop      = 24
	prSetNoNewPrivs    = 38
	prSetSeccomp       = 22
	seccompModeFilter  = 2
	prCapAmbient       = 47
	prCapAmbientClrAll = 4

	linuxCapVersion3 = 0x20080522
	// CHOWN(0), DAC_OVERRIDE(1), FOWNER(3), FSETID(4), KILL(5), SETGID(6), SETUID(7), NET_BIND_SERVICE(10)
	safeCapMask uint32 = (1 << 0) | (1 << 1) | (1 << 3) | (1 << 4) | (1 << 5) | (1 << 6) | (1 << 7) | (1 << 10)
)

type capHeader struct {
	version uint32
	pid     int32
}

type capData struct {
	effective   uint32
	permitted   uint32
	inheritable uint32
}

type sockFprog struct {
	len    uint16
	_      [6]byte
	filter *SockFilter
}

func bringUpLoopback() error {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0)
	if err != nil {
		return fmt.Errorf("socket: %w", err)
	}
	defer syscall.Close(fd)

	var ifr struct {
		name  [16]byte
		flags uint16
		pad   [22]byte
	}
	copy(ifr.name[:], "lo")
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), siocGIFFLAGS, uintptr(unsafe.Pointer(&ifr))); errno != 0 {
		return fmt.Errorf("SIOCGIFFLAGS lo: %w", errno)
	}
	ifr.flags |= iffUpRunning
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), siocSIFFLAGS, uintptr(unsafe.Pointer(&ifr))); errno != 0 {
		return fmt.Errorf("SIOCSIFFLAGS lo: %w", errno)
	}
	return nil
}

func dropCapabilities() error {
	// Clear ambient caps best-effort before shrinking bounding/permitted sets.
	_, _, _ = syscall.Syscall6(syscall.SYS_PRCTL, prCapAmbient, prCapAmbientClrAll, 0, 0, 0, 0)

	for c := 0; c < 64; c++ {
		if c < 32 && (safeCapMask&(1<<uint(c))) != 0 {
			continue
		}
		_, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, prCapBsetDrop, uintptr(c), 0, 0, 0, 0)
		if errno == syscall.EINVAL {
			break
		}
		if errno != 0 && errno != syscall.EPERM {
			return fmt.Errorf("PR_CAPBSET_DROP %d: %w", c, errno)
		}
	}

	hdr := capHeader{version: linuxCapVersion3}
	var data [2]capData
	if _, _, errno := syscall.Syscall(syscall.SYS_CAPGET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0); errno != 0 {
		return fmt.Errorf("capget: %w", errno)
	}
	mask := data[0].permitted & safeCapMask
	data[0] = capData{effective: mask, permitted: mask, inheritable: 0}
	data[1] = capData{}
	if _, _, errno := syscall.Syscall(syscall.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0); errno != 0 {
		return fmt.Errorf("capset: %w", errno)
	}
	return nil
}

func installSeccomp() error {
	if _, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); errno != 0 {
		return fmt.Errorf("PR_SET_NO_NEW_PRIVS: %w", errno)
	}
	prog := BuildSeccompBPF(auditArch, blockedSyscalls())
	fprog := sockFprog{
		len:    uint16(len(prog)),
		filter: &prog[0],
	}
	if _, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, prSetSeccomp, seccompModeFilter, uintptr(unsafe.Pointer(&fprog)), 0, 0, 0); errno != 0 {
		return fmt.Errorf("PR_SET_SECCOMP: %w", errno)
	}
	goruntime.KeepAlive(prog)
	return nil
}

func applySandbox() error {
	if err := dropCapabilities(); err != nil {
		return err
	}
	return installSeccomp()
}
