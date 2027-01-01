// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package wasmlink_test

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/wasmlink"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/testkit/pluginbuild"
)

// wasiImport is a function of WASI 0.2 that an object file imports.
type wasiImport struct{ module, name string }

// TestLinkWASIKnowsTheLibrary: of the functions of WASI that the C library of the
// WASI SDK imports, with which the compiler of C# Plugins links, each has one that
// takes its place, with the type that the library gives it. Only those of its
// sockets are refused.
func TestLinkWASIKnowsTheLibrary(t *testing.T) {
	env, err := pluginbuild.CSharpPDK(filepath.Join("..", "..", ".."))
	pluginbuild.Check(t, err)
	sdk := cmp.Or(env["WASI_SDK_PATH"], os.Getenv("WASI_SDK_PATH"))
	archive, err := os.ReadFile(filepath.Join(sdk, "share", "wasi-sysroot", "lib", "wasm32-wasip2", "libc.a")) //nolint:gosec // G304: the WASI SDK that the tests build with.
	if err != nil {
		t.Fatal(err)
	}
	served, refused := 0, 0
	for f, typ := range wasiImports(t, archive) {
		var m ht.Module
		m.ImportFunc(f.module, f.name, typ)
		m.Memory(1, 0, false)
		m.Export(wasmlink.StackPointerExport, ht.KindGlobal, m.Global(ht.I32, true, 0))
		m.ExportFunc(wasmlink.ReallocExport, m.Func(ht.Sig(ht.Params(ht.I32, ht.I32, ht.I32, ht.I32), ht.I32), nil, ht.I32Const(0)))
		_, err := wasmlink.LinkWASI(m.Encode(), wasmlink.WASIOptions{})
		if !strings.HasPrefix(f.module, "wasi:sockets/") {
			served++
			if err != nil {
				t.Errorf("LinkWASI = %v, want a function in its place", err)
			}
			continue
		}
		refused++
		if err == nil || !strings.Contains(err.Error(), "which a Plugin cannot have") {
			t.Errorf("LinkWASI = %v, want %s %s refused", err, f.module, f.name)
		}
	}
	if served == 0 || refused == 0 {
		t.Errorf("the library imports %d functions and %d of sockets, want both", served, refused)
	}
}

// wasiImports returns the functions of WASI 0.2 that the object files in an
// archive of a C library import, with their types.
func wasiImports(t *testing.T, archive []byte) map[wasiImport]ht.FuncType {
	t.Helper()
	const magic, head, object = "!<arch>\n", 60, "\x00asm\x01\x00\x00\x00"
	rest, ok := bytes.CutPrefix(archive, []byte(magic))
	if !ok {
		t.Fatal("the library is no archive")
	}
	out := map[wasiImport]ht.FuncType{}
	for len(rest) > head {
		size, err := strconv.Atoi(strings.TrimSpace(string(rest[48:58])))
		if err != nil || size > len(rest)-head {
			t.Fatalf("a member of %q bytes", rest[48:58])
		}
		if member, ok := bytes.CutPrefix(rest[head:head+size], []byte(object)); ok {
			objectImports(member, out)
		}
		// Each member begins at an even place.
		rest = rest[min(head+size+size%2, len(rest)):]
	}
	return out
}

// objectImports adds the functions of WASI 0.2 that an object file imports to
// out. sections are those of the file.
func objectImports(sections []byte, out map[wasiImport]ht.FuncType) {
	const typeSection, importSection = 1, 2
	var types []ht.FuncType
	for r := (object{sections}); len(r.b) > 0; {
		id := r.take(1)[0]
		s := object{r.take(r.size())}
		switch id {
		case typeSection:
			for range s.size() {
				s.take(1) // The form of a function type.
				var t ht.FuncType
				for _, v := range []*[]ht.ValType{&t.Params, &t.Results} {
					for _, b := range s.take(s.size()) {
						*v = append(*v, ht.ValType(b))
					}
				}
				types = append(types, t)
			}
		case importSection:
			for range s.size() {
				f := wasiImport{string(s.take(s.size())), string(s.take(s.size()))}
				switch kind := s.take(1)[0]; kind {
				case ht.KindFunc:
					if t := types[s.size()]; strings.HasPrefix(f.module, "wasi:") {
						out[f] = t
					}
				case ht.KindGlobal:
					s.take(2)
				default:
					// A table begins with the type of its elements. The limits of
					// both have a maximum when their flag is odd.
					if kind != ht.KindMemory {
						s.take(1)
					}
					for range 1 + s.size()%2 {
						s.size()
					}
				}
			}
		}
	}
}

// object reads a well-formed object file.
type object struct{ b []byte }

func (o *object) take(n int) []byte {
	b := o.b[:n]
	o.b = o.b[n:]
	return b
}

func (o *object) size() int {
	v, n := binary.Uvarint(o.b)
	o.take(n)
	return int(v) //nolint:gosec // G115: a size in a file that is in memory.
}
