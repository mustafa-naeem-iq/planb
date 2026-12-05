//go:build linux && arm64

package runtime

import "syscall"

const auditArch uint32 = 0xC00000B7 // AUDIT_ARCH_AARCH64

func blockedSyscalls() []uint32 {
	return []uint32{
		syscall.SYS_MOUNT,
		syscall.SYS_UMOUNT2,
		syscall.SYS_PIVOT_ROOT,
		syscall.SYS_CHROOT,
		syscall.SYS_SWAPON,
		syscall.SYS_SWAPOFF,
		syscall.SYS_UNSHARE,
		syscall.SYS_SETNS,
		syscall.SYS_PTRACE,
		syscall.SYS_PROCESS_VM_READV,
		syscall.SYS_PROCESS_VM_WRITEV,
		syscall.SYS_INIT_MODULE,
		syscall.SYS_FINIT_MODULE,
		syscall.SYS_DELETE_MODULE,
		syscall.SYS_KEXEC_LOAD,
		294, // SYS_KEXEC_FILE_LOAD
		syscall.SYS_REBOOT,
		syscall.SYS_ACCT,
		syscall.SYS_ADD_KEY,
		syscall.SYS_REQUEST_KEY,
		syscall.SYS_KEYCTL,
		syscall.SYS_OPEN_BY_HANDLE_AT,
		syscall.SYS_PERF_EVENT_OPEN,
		syscall.SYS_BPF,
		282, // SYS_USERFAULTFD
		425, // SYS_IO_URING_SETUP
	}
}
