package agybin

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func hexBytes(t *testing.T, spec string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(spec, " ", ""))
	if err != nil {
		t.Fatalf("bad hex %q: %v", spec, err)
	}
	return b
}

func TestJccToJmpKeepsTarget(t *testing.T) {
	// test rdx,rdx; jle +0x10; filler.
	body := append(hexBytes(t, "48 85 d2 0f 8e 10 00 00 00"), make([]byte, 0x20)...)
	b, ok := decodeJcc(body, 3, ccLE)
	if !ok {
		t.Fatal("decodeJcc did not match")
	}
	if err := rewriteJccToJmp(body, b); err != nil {
		t.Fatal(err)
	}
	if body[3] != opJmpRel32 || body[8] != opNOP {
		t.Fatalf("bytes % x", body[:9])
	}
	// jle target: 3+6+0x10; jmp target: 3+5+rel.
	if rel := int32(binary.LittleEndian.Uint32(body[4:])); 3+5+int(rel) != 3+6+0x10 {
		t.Fatalf("jmp rel %d lands elsewhere", rel)
	}
}

func TestJccToJmpRejectsOutsideTarget(t *testing.T) {
	body := hexBytes(t, "48 85 d2 0f 8e 00 01 00 00")
	b, ok := decodeJcc(body, 3, ccLE)
	if !ok {
		t.Fatal("decodeJcc did not match")
	}
	if err := rewriteJccToJmp(body, b); err == nil {
		t.Fatal("want an error for a target outside the function")
	}
}

func TestShortSymbolName(t *testing.T) {
	cases := map[string]string{
		"google3/third_party/jetski/cli/model/model.SelectorModel.offersContextWindow": "model.SelectorModel.offersContextWindow",
		"runtime.selectgo":              "runtime.selectgo",
		"google3/a/b.Fn[google3/c/d.T]": "b.Fn[google3/c/d.T]",
	}
	for in, want := range cases {
		if got := shortSymbolName(in); got != want {
			t.Errorf("shortSymbolName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestOriginalSnippetsMatch verifies the structural locators match the exact
// agy 1.5.3 instruction snippets once. End-to-end compatibility across agy
// builds is verified against real executables (TestPinnedBuild / check-agy).
func TestOriginalSnippetsMatch(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		locate func(*image, function) ([]func() error, error)
	}{
		{
			name:   "mcp-call-timeout-call",
			body:   "48 b9 00 08 d6 e8 29 00 00 00",
			locate: locateImm64(defaultMCPCallTimeout.Nanoseconds(), patchedMCPCallTimeout.Nanoseconds()),
		},
		{
			name:   "mcp-call-timeout-error",
			body:   "48 ba 00 08 d6 e8 29 00 00 00",
			locate: locateImm64(defaultMCPCallTimeout.Nanoseconds(), patchedMCPCallTimeout.Nanoseconds()),
		},
		{
			name:   "full-tool-output",
			body:   "48 85 d2 0f 8e 05 00 00 00 90 90 90 90 90 c9 c3",
			locate: locateOutputTruncation,
		},
		{
			name:   "context-gate-1",
			body:   "49 89 e4 49 81 ec 68 3d 00 00 0f 82 00 00 00 00 c9 c3",
			locate: locateReturnTrue,
		},
		{
			name:   "context-gate-3a",
			body:   "81 fa 00 e8 03 00 be 00 e8 03 00 0f 42 f2",
			locate: locateClamp256K,
		},
		{
			name:   "context-gate-4a",
			body:   "83 f8 08 74 05 83 f8 13 75 08 90 90 90 90 90 90 90 90 48 89 c8 c9 c3",
			locate: locateUserInputMaxTokens,
		},
		{
			name:   "context-gate-4b",
			body:   "83 fa 0e 75 0a 48 8b bc 24 18 02 00 00 eb 11 83 fa 17 75 04 31 ff eb 08 48 8b bc 24 10 02 00 00 48 85 ff 7f 01 90 c3",
			locate: locateStepUserInputLimit,
		},
		{
			name:   "full-step-output",
			body:   "83 fa 0e 75 0a 48 8b bc 24 18 02 00 00 eb 11 83 fa 17 75 04 31 ff eb 08 48 8b bc 24 10 02 00 00 48 85 ff 7f 01 90 c3",
			locate: locateStepDefaultLimit,
		},
		{
			name:   "acp-media-mime",
			body:   "49 3b 66 10 76 3c 55 48 89 e5 48 83 ec 10 48 89 44 24 20 e8 48 00 00 00 90 48 83 fb 06 7c 1f 8b 08 0f b7 50 04 48 c1 e2 20 48 09 d1 48 ba 69 6d 61 67 65 2f 00 00 48 39 ca 0f 94 c0 eb 02 31 c0 c9 c3",
			locate: locateReturnTrue,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fn := function{body: hexBytes(t, tc.body)}
			hits, err := tc.locate(nil, fn)
			if err != nil {
				t.Fatalf("locate error: %v", err)
			}
			if len(hits) != 1 {
				t.Fatalf("got %d matches, want 1", len(hits))
			}
			if err := hits[0](); err != nil {
				t.Fatalf("rewrite error: %v", err)
			}
		})
	}
}

func TestMatchGateKindsAroundConcat(t *testing.T) {
	// Exact snippet from agy 1.5.3 customizations.gateKinds:
	// test rcx,rcx; je +0x39; xor eax,eax; lea rbx,[rip+...]; mov ecx,0x1a;
	// mov rdi,[rsp+0x50]; mov rsi,[rsp+0x30]; call concatstring2 (at offset 0x1d);
	// ...; call rdx; test al,al.
	body := hexBytes(t,
		"48 85 c9 74 39 "+
			"31 c0 "+
			"48 8d 1d 00 00 00 00 "+
			"b9 1a 00 00 00 "+
			"48 8b 7c 24 50 "+
			"48 8b 74 24 30 "+
			"e8 00 00 00 00 "+
			"48 8b 94 24 00 01 00 00 "+
			"48 8b 52 20 "+
			"48 89 d9 "+
			"48 89 c3 "+
			"48 8b 84 24 08 01 00 00 "+
			"ff d2 "+
			"84 c0",
	)
	const concatCallAt = 0x1d
	hits := matchGateKindsAroundConcat(body, concatCallAt)
	if len(hits) != 1 {
		t.Fatalf("got %d matches, want 1", len(hits))
	}
	if err := hits[0](); err != nil {
		t.Fatalf("rewrite error: %v", err)
	}
	if body[3] != opJmpRel8 || body[4] != 0x39 {
		t.Fatalf("rewritten branch = %x %x, want eb 39", body[3], body[4])
	}
}

func TestEncodeCallRel32(t *testing.T) {
	dst := make([]byte, 5)
	if err := encodeCallRel32(dst, -0x26d21d9); err != nil {
		t.Fatalf("encodeCallRel32: %v", err)
	}
	if dst[0] != opCallRel32 {
		t.Fatalf("opcode = %#x, want %#x", dst[0], opCallRel32)
	}
	if got := int32(binary.LittleEndian.Uint32(dst[1:])); got != -0x26d21d9 {
		t.Fatalf("rel = %#x, want %#x", got, -0x26d21d9)
	}
	if err := encodeCallRel32(dst, 1<<32); err == nil {
		t.Fatal("want error for out-of-range rel32 displacement")
	}
}

func TestMatchesMorestackSpill(t *testing.T) {
	// Prologue + morestack stub matching authstore.writeFileAtomic:
	//   lea r12, [rsp-0x20]; cmp r12, [r14+0x10]; jbe +0x04; nop*4;
	//   mov [rsp+8],rax; mov [rsp+16],rbx; mov [rsp+24],rcx; mov [rsp+32],rdi; mov [rsp+40],rsi;
	//   call runtime.morestack_noctxt
	basePrefix := "4c 8d 64 24 e0 4d 3b 66 10 0f 86 04 00 00 00 90 90 90 90 "
	fiveArgs := "48 89 44 24 08 48 89 5c 24 10 48 89 4c 24 18 48 89 7c 24 20 48 89 74 24 28 "
	callStub := "e8 00 00 00 00"

	cases := []struct {
		name   string
		spills string
		want   bool
	}{
		{
			name:   "exact_five_arg_regs",
			spills: fiveArgs,
			want:   true,
		},
		{
			name:   "with_align_nop_and_disp0_disp32",
			spills: "48 89 04 24 48 89 5c 24 10 48 89 4c 24 18 48 89 bc 24 20 00 00 00 48 89 74 24 28 66 90 ",
			want:   true,
		},
		{
			name:   "extra_64bit_r8_arg_rejected",
			spills: fiveArgs + "4c 89 44 24 30 ",
			want:   false,
		},
		{
			name:   "extra_32bit_r8d_perm_arg_rejected",
			spills: fiveArgs + "44 89 44 24 30 ",
			want:   false,
		},
		{
			name:   "missing_fifth_arg_rejected",
			spills: "48 89 44 24 08 48 89 5c 24 10 48 89 4c 24 18 48 89 7c 24 20 ",
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := hexBytes(t, basePrefix+tc.spills+callStub)
			callAt := len(body) - 5
			if got := matchesMorestackSpill(body, callAt, atomicWriteArgRegMask); got != tc.want {
				t.Fatalf("matchesMorestackSpill = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHasPrivateFileModeSetup(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			// Exact snippet from cliFileTokenStorage.updateStoredToken.
			name: "token_storage_0600",
			body: "41 b8 80 01 00 00 e8 00 00 00 00",
			want: true,
		},
		{
			// Exact snippet from acpauth.RememberMethod (r8d loaded 19 bytes before call).
			name: "acpauth_remember_method_0600",
			body: "41 b8 80 01 00 00 48 8b 5c 24 30 48 89 c1 48 8b 44 24 38 e8 00 00 00 00",
			want: true,
		},
		{
			name: "world_readable_0644_rejected",
			body: "41 b8 a4 01 00 00 e8 00 00 00 00",
			want: false,
		},
		{
			name: "wrong_register_eax_rejected",
			body: "b8 80 01 00 00 e8 00 00 00 00",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := hexBytes(t, tc.body)
			callAt := len(body) - 5
			if got := hasPrivateFileModeSetup(body, callAt); got != tc.want {
				t.Fatalf("hasPrivateFileModeSetup = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMatchSendRecoveryMessage(t *testing.T) {
	// Exact tail shape of agy 1.5.3 cortex.(*CascadeManager).sendRecoveryMessage:
	//   entry prologue ...; call fmt.Sprintf; ...; call fmt.Sprintf; ...;
	//   call messages.(*Client).Send; test rax, rax; je epilogue;
	//   ... errorreport.ReportErrorContext ...; leave; ret
	prologue := "4c 8d 64 24 f0 4d 3b 66 10 76 30 55 48 89 e5 " // 15 bytes (0x00..0x0e)
	sprintf1 := "e8 00 00 00 00 "                               // offset 0x0f (5 bytes)
	sprintf2 := "e8 00 00 00 00 "                               // offset 0x14 (5 bytes)
	sendCall := "e8 00 00 00 00 "                               // offset 0x19 (5 bytes)

	const (
		sprintf1At = 0x0f
		sprintf2At = 0x14
		sendAt     = 0x19
	)

	t.Run("matches_1_5_3_leave_ret_and_rewrites_entry", func(t *testing.T) {
		// After sendCall (0x1e): test rax,rax (3B) + je +0x05 (2B) -> 0x23+5 = 0x28 (leave; ret).
		tail := "48 85 c0 74 05 e8 00 00 00 00 c9 c3"
		body := hexBytes(t, prologue+sprintf1+sprintf2+sendCall+tail)
		hits := matchSendRecoveryMessage(body, []int{sprintf1At, sprintf2At}, []int{sendAt})
		if len(hits) != 1 {
			t.Fatalf("got %d matches, want 1", len(hits))
		}
		if err := hits[0](); err != nil {
			t.Fatalf("rewrite error: %v", err)
		}
		if !bytes.Equal(body[:len(retZeroX64)], retZeroX64) {
			t.Fatalf("entry bytes = % x, want % x", body[:len(retZeroX64)], retZeroX64)
		}
	})

	t.Run("matches_align_nop_and_add_rsp_pop_rbp_epilogue", func(t *testing.T) {
		// 2-byte align NOP after call, then test rax,rax + je +0x05 -> add rsp,0x10; pop rbp; ret.
		tail := "66 90 48 85 c0 74 05 e8 00 00 00 00 48 83 c4 10 5d c3"
		body := hexBytes(t, prologue+sprintf1+sprintf2+sendCall+tail)
		hits := matchSendRecoveryMessage(body, []int{sprintf1At, sprintf2At}, []int{sendAt})
		if len(hits) != 1 {
			t.Fatalf("got %d matches, want 1", len(hits))
		}
	})

	t.Run("rejects_wrong_sprintf_count", func(t *testing.T) {
		tail := "48 85 c0 74 05 e8 00 00 00 00 c9 c3"
		body := hexBytes(t, prologue+sprintf1+sprintf2+sendCall+tail)
		if hits := matchSendRecoveryMessage(body, []int{sprintf1At}, []int{sendAt}); len(hits) != 0 {
			t.Fatalf("got %d matches with 1 fmt.Sprintf call, want 0", len(hits))
		}
	})

	t.Run("rejects_wrong_send_count", func(t *testing.T) {
		tail := "48 85 c0 74 05 e8 00 00 00 00 c9 c3"
		body := hexBytes(t, prologue+sprintf1+sprintf2+sendCall+tail)
		if hits := matchSendRecoveryMessage(body, []int{sprintf1At, sprintf2At}, []int{sendAt, sendAt}); len(hits) != 0 {
			t.Fatalf("got %d matches with 2 Send calls, want 0", len(hits))
		}
	})

	t.Run("rejects_nonzero_return_before_epilogue", func(t *testing.T) {
		// je lands on `mov eax, 1; leave; ret` instead of directly on epilogue.
		tail := "48 85 c0 74 05 e8 00 00 00 00 b8 01 00 00 00 c9 c3"
		body := hexBytes(t, prologue+sprintf1+sprintf2+sendCall+tail)
		if hits := matchSendRecoveryMessage(body, []int{sprintf1At, sprintf2At}, []int{sendAt}); len(hits) != 0 {
			t.Fatalf("got %d matches when je lands before mov eax,1, want 0", len(hits))
		}
	})
}

// TestPinnedBuild runs against a real agy: AGYBIN_TEST_BIN=/path/antigravity.
func TestPinnedBuild(t *testing.T) {
	src := os.Getenv("AGYBIN_TEST_BIN")
	if src == "" {
		t.Skip("AGYBIN_TEST_BIN not set")
	}
	dir := t.TempDir()
	path, report, err := Derive(src, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range report.Sites {
		if s.Matches != 1 || s.Err != nil {
			t.Errorf("%s %s: %d matches, %v", s.Patch, s.Function, s.Matches, s.Err)
		}
	}
	original, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	derived, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(derived) != len(original) || bytes.Equal(derived, original) {
		t.Fatal("derived copy must differ from the source in content only")
	}
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	before := stat.ModTime()
	again, _, err := Derive(src, dir)
	if err != nil || again != path {
		t.Fatalf("second derive: %s, %v", again, err)
	}
	if stat, _ := os.Stat(again); !stat.ModTime().Equal(before) {
		t.Fatal("an intact cached copy must be reused, not rewritten")
	}
	entries, err := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("cache holds %d files, want the binary and its .sha256", len(entries))
	}
	if filepath.Dir(path) != dir {
		t.Fatalf("derived %s outside %s", path, dir)
	}
}
