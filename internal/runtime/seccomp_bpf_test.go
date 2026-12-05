package runtime

import "testing"

func TestBuildSeccompBPF(t *testing.T) {
	const testArch uint32 = 0xC00000B7
	blocked := []uint32{40, 97, 425}

	prog := BuildSeccompBPF(testArch, blocked)
	wantLen := len(blocked) + 6
	if len(prog) != wantLen {
		t.Fatalf("len(prog) = %d, want %d", len(prog), wantLen)
	}

	// Verify arch check header.
	if prog[0] != (SockFilter{Code: bpfLDW, K: 4}) {
		t.Fatalf("prog[0] = %+v", prog[0])
	}
	if prog[1] != (SockFilter{Code: bpfJMPEQ, JT: 1, JF: 0, K: testArch}) {
		t.Fatalf("prog[1] = %+v", prog[1])
	}
	if prog[2] != (SockFilter{Code: bpfRET, K: seccompRetKillProc}) {
		t.Fatalf("prog[2] = %+v", prog[2])
	}
	if prog[3] != (SockFilter{Code: bpfLDW, K: 0}) {
		t.Fatalf("prog[3] = %+v", prog[3])
	}

	allowIdx := 4 + len(blocked)
	denyIdx := allowIdx + 1

	// Verify every blocked check jumps accurately to denyIdx.
	for i, nr := range blocked {
		idx := 4 + i
		inst := prog[idx]
		if inst.Code != bpfJMPEQ || inst.K != nr || inst.JF != 0 {
			t.Fatalf("prog[%d] = %+v, unexpected fields", idx, inst)
		}
		target := idx + 1 + int(inst.JT)
		if target != denyIdx {
			t.Fatalf("prog[%d] jump target = %d, want %d", idx, target, denyIdx)
		}
	}

	if prog[allowIdx] != (SockFilter{Code: bpfRET, K: seccompRetAllow}) {
		t.Fatalf("prog[allowIdx] = %+v", prog[allowIdx])
	}
	if prog[denyIdx] != (SockFilter{Code: bpfRET, K: seccompRetErrno | errnoEPERM}) {
		t.Fatalf("prog[denyIdx] = %+v", prog[denyIdx])
	}
}
