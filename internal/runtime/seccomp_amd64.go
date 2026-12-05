//go:build linux && amd64

package runtime

import "syscall"

const auditArch uint32 = 0xC000003E // AUDIT_ARCH_X86_64

func blockedSyscalls() []uint32 {
	return []uint32{
		syscall.SYS_MOUNT,
		syscall.SYS_UMOUNT2,
		syscall.SYS_PIVOT_ROOT,
		syscall.SYS_CHROOT,
		syscall.SYS_SWAPON,
		syscall.SYS_SWAPOFF,
		syscall.SYS_UNSHARE,
		308, // SYS_SETNS
		syscall.SYS_PTRACE,
		310, // SYS_PROCESS_VM_READV
		311, // SYS_PROCESS_VM_WRITEV
		syscall.SYS_INIT_MODULE,
		313, // SYS_FINIT_MODULE
		syscall.SYS_DELETE_MODULE,
		syscall.SYS_KEXEC_LOAD,
		320, // SYS_KEXEC_FILE_LOAD
		syscall.SYS_REBOOT,
		syscall.SYS_ACCT,
		syscall.SYS_ADD_KEY,
		syscall.SYS_REQUEST_KEY,
		syscall.SYS_KEYCTL,
		304, // SYS_OPEN_BY_HANDLE_AT
		syscall.SYS_PERF_EVENT_OPEN,
		321, // SYS_BPF
		323, // SYS_USERFAULTFD
		425, // SYS_IO_URING_SETUP
	}
}
