package runtime

const (
	bpfLDW   uint16 = 0x20 // BPF_LD | BPF_W | BPF_ABS
	bpfJMPEQ uint16 = 0x15 // BPF_JMP | BPF_JEQ | BPF_K
	bpfRET   uint16 = 0x06 // BPF_RET | BPF_K

	seccompRetKillProc uint32 = 0x80000000
	seccompRetErrno    uint32 = 0x00050000
	seccompRetAllow    uint32 = 0x7fff0000
	errnoEPERM         uint32 = 1
)

// SockFilter matches Linux struct sock_filter for seccomp-bpf programs.
type SockFilter struct {
	Code uint16
	JT   uint8
	JF   uint8
	K    uint32
}

// BuildSeccompBPF builds a classic seccomp-bpf filter that kills processes on
// mismatched audit architecture, returns EPERM for every syscall in blocked,
// and allows all other syscalls.
func BuildSeccompBPF(arch uint32, blocked []uint32) []SockFilter {
	prog := make([]SockFilter, 0, len(blocked)+6)
	// Load seccomp_data.arch (offset 4) and kill on architecture mismatch.
	prog = append(prog,
		SockFilter{Code: bpfLDW, K: 4},
		SockFilter{Code: bpfJMPEQ, JT: 1, JF: 0, K: arch},
		SockFilter{Code: bpfRET, K: seccompRetKillProc},
		// Load seccomp_data.nr (offset 0).
		SockFilter{Code: bpfLDW, K: 0},
	)
	n := len(blocked)
	for i, nr := range blocked {
		prog = append(prog, SockFilter{
			Code: bpfJMPEQ,
			JT:   uint8(n - i),
			JF:   0,
			K:    nr,
		})
	}
	prog = append(prog,
		SockFilter{Code: bpfRET, K: seccompRetAllow},
		SockFilter{Code: bpfRET, K: seccompRetErrno | errnoEPERM},
	)
	return prog
}
