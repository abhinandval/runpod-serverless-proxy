package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeGGUF writes a GGUF header with every kind of metadata value and the
// given tensor names, but no weights.
func writeGGUF(t *testing.T, name string, tensors ...string) string {
	t.Helper()
	var b bytes.Buffer
	put := func(vs ...any) {
		for _, v := range vs {
			if s, ok := v.(string); ok {
				binary.Write(&b, binary.LittleEndian, uint64(len(s)))
				b.WriteString(s)
				continue
			}
			binary.Write(&b, binary.LittleEndian, v)
		}
	}
	b.WriteString("GGUF")
	put(uint32(3), uint64(len(tensors)), uint64(4))
	put("general.architecture", uint32(8), "qwen35")
	put("qwen35.block_count", uint32(4), uint32(65))
	put("tokenizer.ggml.tokens", uint32(9), uint32(8), uint64(2), "a", "bc")
	put("tokenizer.ggml.token_type", uint32(9), uint32(5), uint64(2), int32(1), int32(1))
	for _, n := range tensors {
		put(n, uint32(2), uint64(4), uint64(4), uint32(0), uint64(0))
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLlamaCppSpeculativeDefault(t *testing.T) {
	const head = "blk.64.nextn.eh_proj.weight"
	mtp := writeGGUF(t, "mtp.gguf", "token_embd.weight", head)
	plain := writeGGUF(t, "plain.gguf", "token_embd.weight", "output.weight")
	truncated := filepath.Join(t.TempDir(), "truncated.gguf")
	if err := os.WriteFile(truncated, []byte("GGUF\x03\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		models []string
		cfg    EngineConfig
		draft  string
		want   string // speculative flags expected in the command
	}{
		{"built-in head is used", []string{mtp}, EngineConfig{}, "", "--spec-type draft-mtp"},
		{"head in a later shard", []string{plain, mtp}, EngineConfig{}, "", "--spec-type draft-mtp"},
		{"model without a head", []string{plain}, EngineConfig{}, "", ""},
		{"unreadable header", []string{truncated}, EngineConfig{}, "", ""},
		{"switched off", []string{mtp}, EngineConfig{SpecType: "none"}, "", "--spec-type none"},
		{"other type chosen", []string{plain}, EngineConfig{SpecType: "ngram-mod"}, "", "--spec-type ngram-mod"},
		{"set in the engine arguments", []string{mtp}, EngineConfig{ExtraArgs: []string{"--spec-type", "none"}}, "", "--spec-type none"},
		{"draft file: llama.cpp detects the type", []string{mtp}, EngineConfig{}, "/d.gguf", "--spec-draft-model /d.gguf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := NewEngine("llama.cpp", tc.cfg)
			if err != nil {
				t.Fatal(err)
			}
			paths := map[Role][]string{RoleModel: tc.models}
			if tc.draft != "" {
				paths[RoleDraft] = []string{tc.draft}
			}
			cmd, err := e.Command(context.Background(), paths)
			if err != nil {
				t.Fatal(err)
			}
			_, got, _ := strings.Cut(strings.Join(cmd.Args, " "), "--jinja")
			if got = strings.TrimSpace(got); got != tc.want {
				t.Errorf("flags = %q, want %q", got, tc.want)
			}
		})
	}
}
