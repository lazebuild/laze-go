package lazewasm_test

import (
	"context"
	"encoding/binary"
	"strings"
	"testing"

	"laze.build/laze"
	"laze.build/laze/lazewasm"
)

// late is a guest whose cabi_realloc runs free when the host frees a region.
type late struct {
	guest
	free func() error
}

func (g *late) Realloc(_ context.Context, _, _, _, size uint32) (uint32, error) {
	if size > 0 {
		return 0, nil
	}
	return 0, g.free()
}

// TestCallsWhileFreeing checks what a guest gets when the host frees a region, once the export has returned:
// EBADF for an fd of the call, and busy for an import.
func TestCallsWhileFreeing(t *testing.T) {
	x, _ := link(t, `{"$schema":"laze:schema","$package":"example:case","i":{"$type":"interface",
		"f":{"$type":"func","params":{"s":"string","to":{"$type":"sink","of":"u8"}}}}}`).Interface("i")
	g := new(late)
	// An iovec at 8 of the 4 bytes at 0.
	binary.LittleEndian.PutUint32(g.mem[12:], 4)
	h := lazewasm.NewHost(g)
	var out strings.Builder
	call := func() error {
		_, err := h.Call(t.Context(), x, 0, []laze.Arg{{Kind: laze.ArgText, Bytes: []byte("late")}, {Kind: laze.ArgSink, Sink: &out}}, &laze.Call{Out: new(laze.Arena)})
		return err
	}
	g.free = func() error {
		if errno, err := h.Ports.Write(g.mem[:], lazewasm.FirstPort, 8, 1, 16); errno != 8 || err != nil {
			t.Errorf("a write of an fd: errno %d, %v", errno, err)
		}
		return nil
	}
	if err := call(); err != nil || out.Len() != 0 {
		t.Errorf("%v, and the sink got %q", err, &out)
	}
	g.free = func() error {
		// No code of the import runs.
		_, err := h.Serve(t.Context(), struct{ laze.Implementation }{}, 0, nil)
		return err
	}
	if err := call(); err == nil || err.Error() != "call_failed: busy" {
		t.Errorf("an import: %v", err)
	}
}
