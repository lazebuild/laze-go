package wasmhost_test

import (
	"encoding/binary"
	"strconv"
	"strings"
)

// sexp is an s-expression of the WAT text: an atom, a string, or a list.
type sexp struct {
	atom string
	str  bool
	list []*sexp
}

// parseWAT returns the first s-expression of src.
func parseWAT(src string) *sexp {
	root := &sexp{}
	stack := []*sexp{root}
	for i := 0; i < len(src); {
		top := stack[len(stack)-1]
		switch c := src[i]; {
		case c == ' ' || c == '\n' || c == '\t' || c == '\r':
			i++
		case c == '(':
			n := &sexp{}
			top.list = append(top.list, n)
			stack = append(stack, n)
			i++
		case c == ')':
			stack = stack[:len(stack)-1]
			i++
		case c == '"':
			var b []byte
			for i++; src[i] != '"'; i++ {
				if src[i] != '\\' {
					b = append(b, src[i])
					continue
				}
				if x, err := strconv.ParseUint(src[i+1:i+3], 16, 8); err == nil {
					b, i = append(b, byte(x)), i+2
				} else {
					b, i = append(b, src[i+1]), i+1
				}
			}
			top.list = append(top.list, &sexp{atom: string(b), str: true})
			i++
		default:
			j := i
			for j < len(src) && !strings.ContainsRune(" \n\t\r()", rune(src[j])) {
				j++
			}
			top.list = append(top.list, &sexp{atom: src[i:j]})
			i = j
		}
	}
	return root.list[0]
}

func (s *sexp) head() string {
	if len(s.list) == 0 {
		return ""
	}
	return s.list[0].atom
}

func uleb(b []byte, x uint64) []byte {
	for {
		c := byte(x & 0x7f)
		if x >>= 7; x == 0 {
			return append(b, c)
		}
		b = append(b, c|0x80)
	}
}

func sleb(b []byte, x int64) []byte {
	for {
		c := byte(x & 0x7f)
		x >>= 7
		if x == 0 && c&0x40 == 0 || x == -1 && c&0x40 != 0 {
			return append(b, c)
		}
		b = append(b, c|0x80)
	}
}

func name(b []byte, s string) []byte { return append(uleb(b, uint64(len(s))), s...) }

func vec(b []byte, items [][]byte) []byte {
	b = uleb(b, uint64(len(items)))
	for _, it := range items {
		b = append(b, it...)
	}
	return b
}

var valTypes = map[string]byte{"i32": 0x7f, "i64": 0x7e, "f32": 0x7d, "f64": 0x7c}

// assemble returns the binary module of the WAT text src: memories, globals, funcs, imports of
// funcs, exports of both, active data, and the instructions that conformance/abi's guests use.
func assemble(src string) []byte {
	m := parseWAT(src)
	funcs, globals := map[string]int{}, map[string]int{}
	var types, imports, decls, mems, globs, exports, codes, data [][]byte
	typeOf := func(fields []*sexp) (int, map[string]int, int) {
		var params, results []byte
		locals := map[string]int{}
		for _, f := range fields {
			if f.head() != "param" && f.head() != "result" {
				continue
			}
			for _, a := range f.list[1:] {
				switch {
				case f.head() == "result":
					results = append(results, valTypes[a.atom])
				case f.head() == "param" && strings.HasPrefix(a.atom, "$"):
					locals[a.atom] = len(params)
				case f.head() == "param":
					params = append(params, valTypes[a.atom])
				}
			}
		}
		t := append(name([]byte{0x60}, string(params)), name(nil, string(results))...)
		for i, u := range types {
			if string(u) == string(t) {
				return i, locals, len(params)
			}
		}
		types = append(types, t)
		return len(types) - 1, locals, len(params)
	}
	// Imports come first in the index space of funcs.
	n := 0
	for _, kind := range []string{"import", "func"} {
		for _, f := range m.list[1:] {
			if f.head() != kind {
				continue
			}
			if kind == "import" {
				f = f.list[3]
			}
			if id := f.list[1].atom; strings.HasPrefix(id, "$") {
				funcs[id] = n
			}
			n++
		}
	}
	nfunc := len(imports)
	for _, f := range m.list[1:] {
		switch f.head() {
		case "import":
			ty, _, _ := typeOf(f.list[3].list[1:])
			imports = append(imports, uleb(append(name(name(nil, f.list[1].atom), f.list[2].atom), 0), uint64(ty)))
			nfunc++
		case "memory":
			exports = append(exports, append(name(nil, f.list[1].list[1].atom), 2, 0))
			mems = append(mems, uleb([]byte{0}, mustUint(f.list[2].atom)))
		case "global":
			globals[f.list[1].atom] = len(globs)
			globs = append(globs, append([]byte{valTypes[f.list[2].list[1].atom], 1}, code(f.list[3:4], nil, nil, nil)...))
		case "func":
			var sig, body, vars []*sexp
			for _, g := range f.list[1:] {
				switch {
				case g.head() == "export":
					exports = append(exports, uleb(append(name(nil, g.list[1].atom), 0), uint64(nfunc)))
				case g.head() == "param" || g.head() == "result":
					sig = append(sig, g)
				case g.head() == "local":
					vars = append(vars, g)
				case g.atom == "" || !strings.HasPrefix(g.atom, "$"):
					body = append(body, g)
				}
			}
			ty, locals, n := typeOf(sig)
			decls = append(decls, uleb(nil, uint64(ty)))
			c := uleb(nil, uint64(len(vars)))
			for i, v := range vars {
				locals[v.list[1].atom] = n + i
				c = append(c, 1, valTypes[v.list[2].atom])
			}
			c = append(c, code(body, funcs, globals, locals)...)
			codes = append(codes, append(uleb(nil, uint64(len(c))), c...))
			nfunc++
		case "data":
			d := append([]byte{0}, code(f.list[1:2], nil, nil, nil)...)
			data = append(data, name(d, f.list[2].atom))
		}
	}
	out := []byte("\x00asm\x01\x00\x00\x00")
	for _, s := range []struct {
		id    byte
		items [][]byte
	}{{1, types}, {2, imports}, {3, decls}, {5, mems}, {6, globs}, {7, exports}, {10, codes}, {11, data}} {
		if len(s.items) > 0 {
			body := vec(nil, s.items)
			out = append(uleb(append(out, s.id), uint64(len(body))), body...)
		}
	}
	return out
}

func mustUint(s string) uint64 {
	x, err := strconv.ParseUint(s, 0, 64)
	if err != nil {
		panic(err)
	}
	return x
}

// immediates is how many atoms follow each instruction that takes some.
var immediates = map[string]int{"i32.const": 1, "i64.const": 1, "local.get": 1, "global.get": 1,
	"global.set": 1, "call": 1, "local.set": 1, "br": 1, "br_if": 1}

var opcodes = map[string]byte{"unreachable": 0x00, "call": 0x10, "local.get": 0x20, "global.get": 0x23,
	"global.set": 0x24, "i32.store": 0x36, "i32.const": 0x41, "i64.const": 0x42, "i32.add": 0x6a,
	"i32.gt_u": 0x4b, "br": 0x0c, "br_if": 0x0d, "return": 0x0f, "drop": 0x1a, "local.set": 0x21, "i32.load": 0x28,
	"i32.eqz": 0x45, "i32.mul": 0x6c}

// code returns the instructions body, folded or flat, and end, with a work stack in place of
// recursion: an entry is an s-expression to emit, or the bytes of an opcode, which opens the block
// label or closes the innermost one.
func code(body []*sexp, funcs, globals, locals map[string]int) []byte {
	type work struct {
		s           *sexp
		b           []byte
		label       string
		open, close bool
	}
	var stack []work
	var labels []string
	pushAll := func(items []*sexp) {
		for i := len(items) - 1; i >= 0; i-- {
			stack = append(stack, work{s: items[i]})
		}
	}
	op := func(o string, imm []*sexp) []byte {
		b := []byte{opcodes[o]}
		switch o {
		case "i32.const":
			return sleb(b, int64(int32(uint32(mustUint(imm[0].atom)))))
		case "i64.const":
			return sleb(b, int64(mustUint(imm[0].atom)))
		case "i32.store", "i32.load":
			return append(b, 2, 0)
		case "br", "br_if":
			for i, l := range labels {
				if l == imm[0].atom {
					return uleb(b, uint64(len(labels)-1-i))
				}
			}
			panic("no block " + imm[0].atom)
		case "local.get", "local.set":
			return uleb(b, uint64(locals[imm[0].atom]))
		case "global.get", "global.set":
			return uleb(b, uint64(globals[imm[0].atom]))
		case "call":
			return uleb(b, uint64(funcs[imm[0].atom]))
		}
		return b
	}
	var out []byte
	// Flat instructions and their immediates become lists, as folded ones are.
	group := func(items []*sexp) []*sexp {
		var g []*sexp
		for i := 0; i < len(items); i++ {
			if items[i].atom == "" {
				g = append(g, items[i])
				continue
			}
			n := immediates[items[i].atom]
			g = append(g, &sexp{list: items[i : i+1+n]})
			i += n
		}
		return g
	}
	pushAll(group(body))
	for len(stack) > 0 {
		w := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if w.s == nil {
			out = append(out, w.b...)
			switch {
			case w.open:
				labels = append(labels, w.label)
			case w.close:
				labels = labels[:len(labels)-1]
			}
			continue
		}
		o := w.s.head()
		if o == "block" || o == "loop" {
			stack = append(stack, work{b: []byte{0x0b}, close: true})
			pushAll(group(w.s.list[2:]))
			stack = append(stack, work{b: []byte{map[string]byte{"block": 0x02, "loop": 0x03}[o], 0x40}, label: w.s.list[1].atom, open: true})
			continue
		}
		if o == "if" {
			var cond, then []*sexp
			for _, k := range w.s.list[1:] {
				if k.head() == "then" {
					then = k.list[1:]
				} else {
					cond = append(cond, k)
				}
			}
			stack = append(stack, work{b: []byte{0x0b}, close: true})
			pushAll(group(then))
			stack = append(stack, work{b: []byte{0x04, 0x40}, open: true})
			pushAll(group(cond))
			continue
		}
		n := immediates[o]
		stack = append(stack, work{b: op(o, w.s.list[1:1+n])})
		pushAll(group(w.s.list[1+n:]))
	}
	return append(out, 0x0b)
}

// info returns the data of the WAT string of conformance/abi's link info: the pair at 4088, 4096
// and the length of list, then list.
func info(list []byte) string {
	var b strings.Builder
	for _, c := range binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, 4096), uint32(len(list))) {
		b.WriteString(`\` + strconv.FormatUint(uint64(c)|0x100, 16)[1:])
	}
	for _, c := range list {
		b.WriteString(`\` + strconv.FormatUint(uint64(c)|0x100, 16)[1:])
	}
	return b.String()
}
