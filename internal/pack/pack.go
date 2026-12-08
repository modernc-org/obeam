// Copyright 2026 The obeam Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pack

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"modernc.org/obeam/internal/beam"
)

// An Image is what the board runs: DESIGN.md section 4, in memory. Region
// lays it out as the bottom of the board's arena, which Patch writes into a
// VM binary and the host tests copy into the VM's arena.
type Image struct {
	Entry                                  uint32   // the code offset of the entry function
	EntryModule, EntryFunction, EntryArity uint32   // the entry's atoms' indexes and arity, for the board's banner
	Atoms                                  []string // by index; WellKnownAtoms first
	Code                                   []uint32 // the instruction stream; Code[0] is halt
	Literals                               []uint32 // the literal heap, at LitBase in the arena
	Funcs                                  []uint32 // quads, by code offset: offset, module atom, function atom, arity with bit 8 set for an export
	Funs                                   []uint32 // triples, by make_fun3's index: code offset, arity, free variables
	Lines                                  []uint32 // triples, by code offset: offset, file index, line
	Files                                  []string // what Lines index
	Structs                                []uint32 // pairs: an Elixir struct's module, an atom, and its fields in their order, a literal list
	Modules                                []string // the modules packed, in order
	Dropped                                int      // functions left out as unreachable
	EntryMFA                               string   // for messages
}

// Options say what to pack.
type Options struct {
	Entry string   // module:function/arity; the first module's main/0 by default
	Lines bool     // keep the line table
	Lib   []string // library modules: packed by what the program reaches, their exports no roots
	Shims []Beam   // library modules in memory, as the obeam command carries its shims: one of a module given otherwise is left out
}

// A Beam is a .beam file's name and bytes.
type Beam struct {
	Name string
	Data []byte
}

type fnKey struct {
	module, name string
	arity        int
}

func (k fnKey) String() string { return fmt.Sprintf("%s:%s/%d", k.module, k.name, k.arity) }

type function struct {
	key    fnKey
	file   *beam.File
	fn     beam.Function
	export bool
	offset uint32 // once laid out
	index  int    // in files' order, for a stable layout
}

type packer struct {
	img       *Image
	opts      Options
	files     []*beam.File
	lib       map[*beam.File]bool
	atoms     map[string]int
	fileIdx   map[string]int
	funcs     map[fnKey]*function
	owners    map[*beam.File]map[int]*function // label -> function
	literals  map[*beam.File][]uint32          // the laid-out term of each literal of a module
	funs      map[*beam.File]map[int]int       // FunT index -> Funs index
	labels    map[*beam.File]map[int]uint32    // label -> code offset
	fixups    []fixup
	funFixups []funFixup
	litFixups []funFixup
	errs      []string
}

type funFixup struct {
	at    int // in Funs, or in Literals for a litFixup
	file  *beam.File
	label int
}

type fixup struct {
	at    int
	file  *beam.File
	label int
}

// has reports whether a module is among the files.
func (p *packer) has(module string) bool {
	for _, g := range p.files {
		if g.Module == module {
			return true
		}
	}
	return false
}

// Pack packs the modules of the files into one image.
func Pack(paths []string, opts Options) (*Image, error) {
	if len(paths) == 0 {
		return nil, errors.New("no module to pack")
	}
	p := &packer{
		img:      &Image{},
		opts:     opts,
		atoms:    map[string]int{},
		fileIdx:  map[string]int{},
		funcs:    map[fnKey]*function{},
		owners:   map[*beam.File]map[int]*function{},
		literals: map[*beam.File][]uint32{},
		funs:     map[*beam.File]map[int]int{},
		labels:   map[*beam.File]map[int]uint32{},
		lib:      map[*beam.File]bool{},
	}
	for _, name := range WellKnownAtoms {
		p.atom(name)
	}
	for i, path := range append(append([]string(nil), paths...), opts.Lib...) {
		f, err := beam.ReadFile(path)
		if err != nil {
			return nil, err
		}
		p.lib[f] = i >= len(paths)
		if p.has(f.Module) {
			return nil, fmt.Errorf("%s: module %s twice", path, f.Module)
		}
		p.files = append(p.files, f)
		p.img.Modules = append(p.img.Modules, f.Module)
	}
	for _, b := range opts.Shims {
		f, err := beam.Read(b.Name, b.Data)
		if err != nil {
			return nil, err
		}
		if p.has(f.Module) {
			continue
		}
		p.lib[f] = true
		p.files = append(p.files, f)
		p.img.Modules = append(p.img.Modules, f.Module)
	}
	if err := p.collect(); err != nil {
		return nil, err
	}
	entry, err := p.entry()
	if err != nil {
		return nil, err
	}
	kept := p.reach(entry)
	used := map[*beam.File]bool{}
	for _, fn := range kept {
		used[fn.file] = true
	}
	for _, f := range p.files {
		if !used[f] {
			continue
		}
		if err := p.layoutLiterals(f); err != nil {
			return nil, err
		}
	}
	for _, f := range p.files {
		if err := p.structFields(f); err != nil {
			return nil, err
		}
	}
	p.img.Code = append(p.img.Code, uint32(OpHalt))
	for _, fn := range kept {
		p.emitFunction(fn)
	}
	for _, fx := range p.fixups {
		off, ok := p.labels[fx.file][fx.label]
		if !ok {
			p.errorf("%s: label %d is nowhere", fx.file.Name, fx.label)
			continue
		}
		p.img.Code[fx.at] = off
	}
	for _, fx := range p.funFixups {
		off, ok := p.labels[fx.file][fx.label]
		if !ok {
			p.errorf("%s: a fun's label %d is nowhere", fx.file.Name, fx.label)
			continue
		}
		p.img.Funs[fx.at] = off
	}
	for _, fx := range p.litFixups {
		off, ok := p.labels[fx.file][fx.label]
		if !ok {
			p.errorf("%s: an external fun's label %d is nowhere", fx.file.Name, fx.label)
			continue
		}
		p.img.Literals[fx.at] = off
	}
	if len(p.errs) > 0 {
		return nil, errors.New(strings.Join(p.errs, "\n"))
	}
	p.img.Entry = p.funcs[entry].offset
	p.img.EntryMFA = entry.String()
	p.img.EntryModule = uint32(p.atom(entry.module))
	p.img.EntryFunction = uint32(p.atom(entry.name))
	p.img.EntryArity = uint32(entry.arity)
	for i := 0; i < len(p.img.Funcs); i += 4 {
		fn := p.funcs[fnKey{p.img.Atoms[p.img.Funcs[i+1]], p.img.Atoms[p.img.Funcs[i+2]], int(p.img.Funcs[i+3] & 0xff)}]
		p.img.Funcs[i] = fn.offset
	}
	sort.Sort(quads(p.img.Funcs))
	return p.img, nil
}

type quads []uint32

func (q quads) Len() int           { return len(q) / 4 }
func (q quads) Less(i, j int) bool { return q[4*i] < q[4*j] }
func (q quads) Swap(i, j int) {
	for k := 0; k < 4; k++ {
		q[4*i+k], q[4*j+k] = q[4*j+k], q[4*i+k]
	}
}

func (p *packer) errorf(format string, args ...any) {
	p.errs = append(p.errs, fmt.Sprintf(format, args...))
}

func (p *packer) atom(name string) int {
	if i, ok := p.atoms[name]; ok {
		return i
	}
	i := len(p.img.Atoms)
	p.atoms[name] = i
	p.img.Atoms = append(p.img.Atoms, name)
	return i
}

func (p *packer) fileIndex(name string) int {
	if i, ok := p.fileIdx[name]; ok {
		return i
	}
	i := len(p.img.Files)
	p.fileIdx[name] = i
	p.img.Files = append(p.img.Files, name)
	return i
}

// collect finds every function of every module, which labels are whose, and
// which are exported.
func (p *packer) collect() error {
	for _, f := range p.files {
		fns, err := f.Functions()
		if err != nil {
			return err
		}
		exported := map[fnKey]bool{}
		for _, e := range f.Exports {
			exported[fnKey{f.Module, e.Name, e.Arity}] = true
		}
		p.owners[f] = map[int]*function{}
		for _, fn := range fns {
			k := fnKey{f.Module, fn.Name, fn.Arity}
			if fn.Arity > MaxArity {
				return fmt.Errorf("%s: %s has %d arguments, and the VM keeps %d X registers across a switch", f.Name, k, fn.Arity, MaxArity)
			}
			x := &function{key: k, file: f, fn: fn, export: exported[k], index: len(p.funcs)}
			p.funcs[k] = x
			for _, in := range fn.Instrs {
				if in.Op == beam.OpLabel {
					p.owners[f][int(in.Args[0].Val)] = x
				}
			}
		}
	}
	return nil
}

func (p *packer) entry() (fnKey, error) {
	s := p.opts.Entry
	if s == "" {
		s = p.files[0].Module + ":main/0"
	}
	mod, rest, ok := strings.Cut(s, ":")
	name, as, ok2 := strings.Cut(rest, "/")
	arity, err := strconv.Atoi(as)
	if !ok || !ok2 || err != nil {
		return fnKey{}, fmt.Errorf("entry %q is not module:function/arity", s)
	}
	k := fnKey{mod, name, arity}
	fn, found := p.funcs[k]
	if !found {
		return fnKey{}, fmt.Errorf("entry %s: no such function in the modules packed", k)
	}
	if !fn.export {
		return fnKey{}, fmt.Errorf("entry %s is not exported", k)
	}
	return k, nil
}

// reach returns the functions the entry and the exports reach, in a stable
// order, and counts the rest as dropped. module_info/0 and /1 are dropped
// whatever reaches them, and Elixir's __info__/1: nothing on the board
// answers them.
func (p *packer) reach(entry fnKey) []*function {
	seen := map[fnKey]bool{}
	var work []*function
	add := func(fn *function) {
		if fn == nil || seen[fn.key] {
			return
		}
		if fn.key.name == "module_info" && (fn.key.arity == 0 || fn.key.arity == 1) ||
			fn.key.name == "__info__" && fn.key.arity == 1 {
			return
		}
		seen[fn.key] = true
		work = append(work, fn)
	}
	add(p.funcs[entry])
	var all []*function
	for _, fn := range p.funcs {
		all = append(all, fn)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].index < all[j].index })
	for _, fn := range all {
		// An Elixir struct's __struct__/0 and /1 are the compiler's: a
		// struct literal is expanded at compile time.
		if fn.export && !p.lib[fn.file] && fn.key.name != "__struct__" {
			add(fn)
		}
	}
	for _, f := range p.files {
		for _, t := range f.Literals {
			if t.Kind == beam.TermExport {
				add(p.funcs[fnKey{t.Atom, t.Elems[0].Atom, int(t.Elems[1].Int)}])
			}
		}
	}
	for i := 0; i < len(work); i++ {
		fn := work[i]
		f := fn.file
		for _, in := range fn.fn.Instrs {
			switch in.Op {
			case beam.OpCall, beam.OpCallLast, beam.OpCallOnly:
				add(p.owners[f][int(in.Args[1].Val)])
			case beam.OpMakeFun3:
				if i := int(in.Args[0].Val); i < len(f.Funs) {
					add(p.owners[f][f.Funs[i].Label])
				}
			case beam.OpCallExt, beam.OpCallExtLast, beam.OpCallExtOnly:
				if m, ok := f.Import(in); ok {
					add(p.funcs[fnKey{m.Module, m.Function, m.Arity}])
				}
			}
		}
	}
	p.img.Dropped = len(p.funcs) - len(work)
	sort.Slice(work, func(i, j int) bool { return work[i].index < work[j].index })
	return work
}

// layoutLiterals lays the literals of a module out in the literal heap.
func (p *packer) layoutLiterals(f *beam.File) error {
	terms := make([]uint32, len(f.Literals))
	for i, t := range f.Literals {
		v, err := p.layoutTerm(t)
		if err != nil {
			return fmt.Errorf("%s: literal %d, %s: %w", f.Name, i, t, err)
		}
		terms[i] = v
	}
	p.literals[f] = terms
	return nil
}

func (p *packer) layoutTerm(t beam.Term) (uint32, error) {
	switch t.Kind {
	case beam.TermNil:
		return Nil, nil
	case beam.TermInt:
		return p.layoutInt(t.Int), nil
	case beam.TermBig:
		return 0, errors.New("an integer beyond 64 bits, which the board has no bignums for")
	case beam.TermFloat:
		at := len(p.img.Literals)
		p.img.Literals = append(p.img.Literals, Header(HdrFloat, 1), math.Float32bits(float32(t.Float)))
		return BoxedPtr(LitBase + at), nil
	case beam.TermAtom:
		return Atom(p.atom(t.Atom)), nil
	case beam.TermList:
		tail := uint32(Nil)
		if t.Tail != nil {
			v, err := p.layoutTerm(*t.Tail)
			if err != nil {
				return 0, err
			}
			tail = v
		}
		for i := len(t.Elems) - 1; i >= 0; i-- {
			h, err := p.layoutTerm(t.Elems[i])
			if err != nil {
				return 0, err
			}
			at := len(p.img.Literals)
			p.img.Literals = append(p.img.Literals, h, tail)
			tail = ListPtr(LitBase + at)
		}
		return tail, nil
	case beam.TermTuple:
		elems := make([]uint32, len(t.Elems))
		for i, e := range t.Elems {
			v, err := p.layoutTerm(e)
			if err != nil {
				return 0, err
			}
			elems[i] = v
		}
		at := len(p.img.Literals)
		p.img.Literals = append(p.img.Literals, Header(HdrTuple, len(elems)))
		p.img.Literals = append(p.img.Literals, elems...)
		return BoxedPtr(LitBase + at), nil
	case beam.TermBinary:
		n := len(t.Bytes)
		longs := (n + 3) / 4
		at := len(p.img.Literals)
		p.img.Literals = append(p.img.Literals, Header(HdrBinary, 1+longs), uint32(n))
		for i := 0; i < longs; i++ {
			var w uint32
			for j := 0; j < 4 && 4*i+j < n; j++ {
				w |= uint32(t.Bytes[4*i+j]) << (8 * j)
			}
			p.img.Literals = append(p.img.Literals, w)
		}
		return BoxedPtr(LitBase + at), nil
	case beam.TermBitstring:
		return 0, errors.New("a bitstring, which is not in version 1")
	case beam.TermMap:
		keys, vals := sortedPairs(t)
		funs := 0
		for _, k := range keys {
			if k.Kind == beam.TermExport {
				funs++
			}
		}
		if funs > 1 {
			return 0, errors.New("a map keyed by more than one fun, which the VM orders otherwise than the packer can")
		}
		elems := make([]uint32, 0, 2*len(keys))
		for _, e := range append(keys, vals...) {
			v, err := p.layoutTerm(e)
			if err != nil {
				return 0, err
			}
			elems = append(elems, v)
		}
		at := len(p.img.Literals)
		p.img.Literals = append(p.img.Literals, Header(HdrMap, len(elems)))
		p.img.Literals = append(p.img.Literals, elems...)
		return BoxedPtr(LitBase + at), nil
	case beam.TermExport:
		m := beam.MFA{Module: t.Atom, Function: t.Elems[0].Atom, Arity: int(t.Elems[1].Int)}
		at := len(p.img.Literals)
		if bif, ok := bifIndex(m); ok {
			p.img.Literals = append(p.img.Literals, Header(HdrFun, FunHeadLongs), uint32(bif), FunHead(m.Arity, 0, FunBif))
			return BoxedPtr(LitBase + at), nil
		}
		fn, ok := p.funcs[fnKey{m.Module, m.Function, m.Arity}]
		if !ok {
			return 0, fmt.Errorf("fun %s, which is no BIF and no function of the modules packed", m)
		}
		p.img.Literals = append(p.img.Literals, Header(HdrFun, FunHeadLongs), 0, FunHead(m.Arity, 0, FunExport))
		p.litFixups = append(p.litFixups, funFixup{at: at + 1, file: fn.file, label: fn.fn.Entry})
		return BoxedPtr(LitBase + at), nil
	}
	return 0, fmt.Errorf("a term of kind %d", t.Kind)
}

// layoutInt makes a small integer's term, or lays out a 64-bit one.
func (p *packer) layoutInt(v int64) uint32 {
	if v >= SmallMin && v <= SmallMax {
		return Small(v)
	}
	at := len(p.img.Literals)
	p.img.Literals = append(p.img.Literals, Header(HdrInt64, 2), uint32(v), uint32(v>>32))
	return BoxedPtr(LitBase + at)
}

func (p *packer) emit(words ...uint32) {
	p.img.Code = append(p.img.Code, words...)
}

func (p *packer) emitLabel(f *beam.File, label int) {
	p.fixups = append(p.fixups, fixup{at: len(p.img.Code), file: f, label: label})
	p.emit(0)
}

// emitFunction lays one function out and translates it.
func (p *packer) emitFunction(fn *function) {
	f := fn.file
	if p.labels[f] == nil {
		p.labels[f] = map[int]uint32{}
	}
	fn.offset = 0
	exported := uint32(0)
	if fn.export {
		exported = 1 << 8
	}
	p.img.Funcs = append(p.img.Funcs, 0, uint32(p.atom(fn.key.module)), uint32(p.atom(fn.key.name)), uint32(fn.key.arity)|exported)
	// at is the source line of the instructions that follow, from the last
	// line instruction, so that a refusal begins with file:line, as a
	// compiler's message does; with none known it begins with the .beam
	// file's name.
	at := f.Name
	where := func(in beam.Instr) string {
		return fmt.Sprintf("%s: %s, %s at code offset %d", at, fn.key, in.Op, in.Offset)
	}
	for i, in := range fn.fn.Instrs {
		switch in.Op {
		case beam.OpLabel:
			l := int(in.Args[0].Val)
			p.labels[f][l] = uint32(len(p.img.Code))
			if i+1 < len(fn.fn.Instrs) && fn.fn.Instrs[i+1].Op == beam.OpFuncInfo || i+2 < len(fn.fn.Instrs) && fn.fn.Instrs[i+1].Op == beam.OpLine && fn.fn.Instrs[i+2].Op == beam.OpFuncInfo {
				continue
			}
			if fn.offset == 0 {
				fn.offset = uint32(len(p.img.Code))
			}
			continue
		case beam.OpLine:
			file, line, ok := f.Lines.Location(in.Args[0].Val)
			at = f.Name
			if ok {
				at = fmt.Sprintf("%s:%d", file, line)
			}
			if p.opts.Lines && ok {
				off := uint32(len(p.img.Code))
				n := len(p.img.Lines)
				if n >= 3 && p.img.Lines[n-3] == off {
					p.img.Lines = p.img.Lines[:n-3]
				}
				p.img.Lines = append(p.img.Lines, off, uint32(p.fileIndex(file)), uint32(line))
			}
			continue
		case beam.OpIntCodeEnd:
			continue
		case beam.OpFuncInfo:
			p.emit(opw(beam.OpFuncInfo), Atom(p.atom(fn.key.module)), Atom(p.atom(fn.key.name)), uint32(fn.key.arity))
			continue
		case beam.OpCallExt, beam.OpCallExtLast, beam.OpCallExtOnly:
			m, ok := f.Import(in)
			if !ok {
				p.errorf("%s: an import that is not in the table", where(in))
				continue
			}
			arity := uint32(in.Args[0].Val)
			if bif, ok := bifIndex(m); ok {
				p.emit(opw(OpCallBif), arity, uint32(bif))
				switch in.Op {
				case beam.OpCallExtLast:
					p.emit(opw(beam.OpDeallocate), uint32(in.Args[2].Val), opw(beam.OpReturn))
				case beam.OpCallExtOnly:
					p.emit(opw(beam.OpReturn))
				}
				continue
			}
			target, ok := p.funcs[fnKey{m.Module, m.Function, m.Arity}]
			if !ok {
				p.errorf("%s: calls %s, which is no BIF and no function of the modules packed", where(in), m)
				continue
			}
			switch in.Op {
			case beam.OpCallExt:
				p.emit(opw(beam.OpCall), arity)
				p.emitTarget(target)
			case beam.OpCallExtLast:
				p.emit(opw(beam.OpCallLast), arity)
				p.emitTarget(target)
				p.emit(uint32(in.Args[2].Val))
			case beam.OpCallExtOnly:
				p.emit(opw(beam.OpCallOnly), arity)
				p.emitTarget(target)
			}
			continue
		case beam.OpBif0, beam.OpBif1, beam.OpBif2, beam.OpGcBif1, beam.OpGcBif2, beam.OpGcBif3:
			m, ok := f.Import(in)
			if !ok {
				p.errorf("%s: an import that is not in the table", where(in))
				continue
			}
			bif, ok := bifIndex(m)
			if !ok {
				p.errorf("%s: calls %s, which is no BIF of the VM", where(in), m)
				continue
			}
			imp := 0
			if in.Op != beam.OpBif0 {
				imp = 1
			}
			if in.Op == beam.OpGcBif1 || in.Op == beam.OpGcBif2 || in.Op == beam.OpGcBif3 {
				imp = 2
			}
			p.emit(opw(in.Op))
			for j, a := range in.Args {
				if j == imp {
					p.emit(uint32(bif))
					continue
				}
				p.emitArg(f, a, where(in))
			}
			continue
		case beam.OpBsCreateBin:
			p.emitBsCreateBin(f, in, where(in))
			continue
		case beam.OpBsMatch:
			p.emitBsMatch(f, in, where(in))
			continue
		case beam.OpBsStartMatch4:
			// Its fail operand is no_fail or resume where the compiler
			// knows the source is a binary or a match context: 0, no label.
			p.emit(opw(in.Op))
			if in.Args[0].Kind == beam.ArgAtom {
				p.emit(0)
			} else {
				p.emitArg(f, in.Args[0], where(in))
			}
			for _, a := range in.Args[1:] {
				p.emitArg(f, a, where(in))
			}
			continue
		case beam.OpMakeFun3:
			idx := int(in.Args[0].Val)
			if idx >= len(f.Funs) {
				p.errorf("%s: fun %d of %d", where(in), idx, len(f.Funs))
				continue
			}
			p.emit(opw(beam.OpMakeFun3), uint32(p.funIndex(f, idx)))
			p.emitArg(f, in.Args[1], where(in))
			p.emitArg(f, in.Args[2], where(in))
			continue
		}
		if !p.supported(in.Op) {
			p.errorf("%s: an instruction the VM does not have", where(in))
			continue
		}
		p.emit(opw(in.Op))
		for _, a := range in.Args {
			p.emitArg(f, a, where(in))
		}
	}
	if fn.offset == 0 {
		p.errorf("%s: %s has no entry label", f.Name, fn.key)
	}
}

// emitTarget emits the code offset of a function, fixed up once it is known.
func (p *packer) emitTarget(fn *function) {
	p.fixups = append(p.fixups, fixup{at: len(p.img.Code), file: fn.file, label: fn.fn.Entry})
	p.emit(0)
}

// funIndex returns the image's index of a module's fun, making the entry if
// it is new.
func (p *packer) funIndex(f *beam.File, idx int) int {
	if p.funs[f] == nil {
		p.funs[f] = map[int]int{}
	}
	if i, ok := p.funs[f][idx]; ok {
		return i
	}
	l := f.Funs[idx]
	if l.Arity > MaxArity {
		p.errorf("%s: a fun of %s with %d arguments and free variables together, and the VM keeps %d X registers across a switch", f.Name, l.Name, l.Arity, MaxArity)
	}
	i := len(p.img.Funs) / 3
	p.funs[f][idx] = i
	p.img.Funs = append(p.img.Funs, 0, uint32(l.Arity), uint32(l.NumFree))
	p.funFixups = append(p.funFixups, funFixup{at: len(p.img.Funs) - 3, file: f, label: l.Label})
	return i
}

func (p *packer) emitArg(f *beam.File, a beam.Arg, where string) {
	switch a.Kind {
	case beam.ArgU, beam.ArgH:
		p.emit(uint32(a.Val))
	case beam.ArgI:
		if a.Big != nil {
			p.errorf("%s: an integer beyond 64 bits", where)
			p.emit(0)
			return
		}
		p.emit(p.layoutInt(a.Val))
	case beam.ArgAtom:
		if a.Val == 0 {
			p.emit(Nil)
			return
		}
		p.emit(Atom(p.atom(f.Atoms[a.Val])))
	case beam.ArgX:
		p.emit(XReg(int(a.Val)))
	case beam.ArgY:
		p.emit(YReg(int(a.Val)))
	case beam.ArgF:
		if a.Val == 0 {
			p.emit(0)
			return
		}
		p.emitLabel(f, int(a.Val))
	case beam.ArgLiteral:
		p.emit(p.literals[f][a.Val])
	case beam.ArgList:
		p.emit(uint32(len(a.List)))
		for _, e := range a.List {
			p.emitArg(f, e, where)
		}
	case beam.ArgAlloc:
		n := uint32(0)
		for i := 0; i+1 < len(a.List); i += 2 {
			switch a.List[i].Val {
			case 0: // words
				n += uint32(a.List[i+1].Val)
			case 1: // floats: a header and the float
				n += 2 * uint32(a.List[i+1].Val)
			case 2: // funs: a header and the fun's head, the environment being counted in words
				n += (1 + FunHeadLongs) * uint32(a.List[i+1].Val)
			}
		}
		p.emit(n)
	case beam.ArgTyped:
		p.emitArg(f, *a.Reg, where)
	case beam.ArgFR:
		p.emit(uint32(a.Val))
	default:
		p.errorf("%s: an operand of kind %s", where, a.Kind)
		p.emit(0)
	}
}

// supported says which of genop's instructions the VM runs as they are, their
// operands resolved. The ones translated above are not here.
func (p *packer) supported(op beam.Opcode) bool {
	switch op {
	case beam.OpCall, beam.OpCallLast, beam.OpCallOnly,
		beam.OpAllocate, beam.OpAllocateHeap, beam.OpDeallocate, beam.OpInitYregs, beam.OpTrim, beam.OpSwap,
		beam.OpTestHeap, beam.OpReturn, beam.OpMove, beam.OpJump,
		beam.OpSelectVal, beam.OpSelectTupleArity,
		beam.OpIsLt, beam.OpIsGe, beam.OpIsEq, beam.OpIsNe, beam.OpIsEqExact, beam.OpIsNeExact,
		beam.OpIsInteger, beam.OpIsFloat, beam.OpIsNumber, beam.OpIsAtom, beam.OpIsPid, beam.OpIsReference,
		beam.OpIsPort, beam.OpIsNil, beam.OpIsBinary, beam.OpIsList, beam.OpIsNonemptyList, beam.OpIsTuple,
		beam.OpTestArity, beam.OpIsTaggedTuple, beam.OpIsBoolean, beam.OpIsFunction, beam.OpIsFunction2,
		beam.OpIsMap, beam.OpIsBitstr,
		beam.OpPutMapAssoc, beam.OpPutMapExact, beam.OpGetMapElements, beam.OpHasMapFields,
		beam.OpBsGetTail, beam.OpBsGetPosition, beam.OpBsSetPosition, beam.OpBsGetBinary2,
		beam.OpBsGetInteger2, beam.OpBsSkipBits2, beam.OpBsGetUtf8, beam.OpBsSkipUtf8,
		beam.OpBsTestTail2, beam.OpBsTestUnit, beam.OpBsInitWritable, beam.OpBsStartMatch3,
		beam.OpApply, beam.OpApplyLast,
		beam.OpGetList, beam.OpGetHd, beam.OpGetTl, beam.OpPutList, beam.OpPutTuple2,
		beam.OpGetTupleElement, beam.OpSetTupleElement, beam.OpUpdateRecord,
		beam.OpCallFun, beam.OpCallFun2,
		beam.OpSend, beam.OpLoopRec, beam.OpLoopRecEnd, beam.OpWait, beam.OpWaitTimeout, beam.OpTimeout,
		beam.OpRemoveMessage, beam.OpRecvMarkerBind, beam.OpRecvMarkerClear, beam.OpRecvMarkerReserve,
		beam.OpRecvMarkerUse,
		beam.OpTry, beam.OpTryEnd, beam.OpTryCase, beam.OpTryCaseEnd, beam.OpCatch, beam.OpCatchEnd,
		beam.OpRaise, beam.OpBuildStacktrace, beam.OpRawRaise,
		beam.OpFmove, beam.OpFconv, beam.OpFadd, beam.OpFsub, beam.OpFmul, beam.OpFdiv, beam.OpFnegate,
		beam.OpBadmatch, beam.OpCaseEnd, beam.OpIfEnd, beam.OpBadrecord:
		return true
	}
	return false
}

// The kinds of a bs_create_bin segment in the image.
const (
	SegBinary  = 0          // a binary, all of it or its first Size*Unit bits; a string of the module's is a literal binary
	SegInteger = 1          // an integer in Size*Unit bits
	SegUTF8    = 2          // a code point in UTF-8
	SegAll     = 0xffffffff // a segment's Size: all of the binary
	SegLittle  = 1          // a segment's flags: little-endian
)

// emitBsCreateBin writes bs_create_bin as the VM takes it: Fail, Alloc, Live,
// Unit and Dst as they are, then the count of segments and, for each, its
// kind, unit, flags, source and size. A string segment, an offset into the
// module's string table, becomes a literal binary of its bytes; append and
// private_append, a binary to go on from, are a binary of all of it, since
// the VM makes a new one. Floats and UTF-16 and -32 are refused.
func (p *packer) emitBsCreateBin(f *beam.File, in beam.Instr, where string) {
	if len(in.Args) != 6 || in.Args[5].Kind != beam.ArgList || len(in.Args[5].List)%6 != 0 {
		p.errorf("%s: bs_create_bin of an unexpected shape", where)
		return
	}
	p.emit(opw(in.Op))
	for _, a := range in.Args[:5] {
		p.emitArg(f, a, where)
	}
	list := in.Args[5].List
	p.emit(uint32(len(list) / 6))
	for k := 0; k < len(list); k += 6 {
		typ, unit, flags, src, size := list[k], list[k+2], list[k+3], list[k+4], list[k+5]
		if typ.Kind != beam.ArgAtom {
			p.errorf("%s: a segment's type is no atom", where)
			return
		}
		name := f.Atoms[typ.Val]
		fl := uint32(0)
		if flags.Kind == beam.ArgLiteral && flags.Val < int64(len(f.Literals)) {
			for _, e := range f.Literals[flags.Val].Elems {
				if e.Kind == beam.TermAtom && e.Atom == "little" {
					fl |= SegLittle
				}
			}
		}
		switch name {
		case "string":
			n := int(size.Val)
			off := int(src.Val)
			if off < 0 || n < 0 || off+n > len(f.Strings) {
				p.errorf("%s: a string segment past the string table", where)
				return
			}
			lit, err := p.layoutTerm(beam.Term{Kind: beam.TermBinary, Bytes: f.Strings[off : off+n]})
			if err != nil {
				p.errorf("%s: %v", where, err)
				return
			}
			p.emit(SegBinary, 8, 0, lit, SegAll)
			continue
		case "binary", "append", "private_append":
			p.emit(SegBinary, uint32(unit.Val), fl)
		case "integer":
			p.emit(SegInteger, uint32(unit.Val), fl)
		case "utf8":
			p.emit(SegUTF8, 1, fl)
		default:
			p.errorf("%s: a %s segment, which the VM does not make", where, name)
			return
		}
		p.emitArg(f, src, where)
		if size.Kind == beam.ArgAtom && f.Atoms[size.Val] == "all" || name == "append" || name == "private_append" || name == "utf8" {
			p.emit(SegAll)
		} else {
			p.emitArg(f, size, where)
		}
	}
}

// The commands of bs_match in the image: each its code and operands, the
// operands as bs_match has them but for the flags, which are a field's
// flags as the other bs_ instructions have them, and the sizes and units,
// which are plain numbers.
const (
	BsEnsureAtLeast = 0 // Size Unit: at least Size bits are left, and a multiple of Unit after them
	BsEnsureExactly = 1 // Size: exactly Size bits are left
	BsInteger       = 2 // Live Flags Size Unit Dst: an integer of Size*Unit bits
	BsBinary        = 3 // Live Flags Size Unit Dst: a binary of Size*Unit bits
	BsSkip          = 4 // Size: Size bits passed over
	BsGetTail       = 5 // Live Unit Dst: the rest, a binary
	BsEqual         = 6 // Size Value: the next Size bits are the integer Value

	BsLittle = 2 // a field's flags: little-endian
	BsSigned = 4 // and signed
)

// emitBsMatch writes bs_match as the VM takes it: Fail and Ctx as they are,
// then how many longs of commands follow, and the commands. The compiler
// writes them as one flat list of the commands' names and operands.
func (p *packer) emitBsMatch(f *beam.File, in beam.Instr, where string) {
	if len(in.Args) != 3 || in.Args[2].Kind != beam.ArgList {
		p.errorf("%s: bs_match of an unexpected shape", where)
		return
	}
	p.emit(opw(in.Op))
	p.emitArg(f, in.Args[0], where)
	p.emitArg(f, in.Args[1], where)
	count := len(p.img.Code)
	p.emit(0)
	list := in.Args[2].List
	num := func(a beam.Arg) uint32 {
		if a.Kind != beam.ArgU && a.Kind != beam.ArgI || a.Big != nil {
			p.errorf("%s: a size of bs_match that is no number", where)
		}
		return uint32(a.Val)
	}
	flags := func(a beam.Arg) uint32 {
		if a.Kind != beam.ArgLiteral {
			return 0
		}
		r := uint32(0)
		for _, e := range f.Literals[a.Val].Elems {
			switch e.Atom {
			case "little":
				r |= BsLittle
			case "signed":
				r |= BsSigned
			case "native":
				p.errorf("%s: a native-endian segment", where)
			}
		}
		return r
	}
	for i := 0; i < len(list); {
		if list[i].Kind != beam.ArgAtom {
			p.errorf("%s: bs_match of an unexpected shape", where)
			return
		}
		name := f.Atoms[list[i].Val]
		need := map[string]int{"ensure_at_least": 3, "ensure_exactly": 2, "integer": 6, "binary": 6, "skip": 2, "get_tail": 4, "=:=": 4}[name]
		if need == 0 || i+need > len(list) {
			p.errorf("%s: a bs_match command %s, which the VM does not have", where, name)
			return
		}
		a := list[i+1 : i+need]
		switch name {
		case "ensure_at_least":
			p.emit(BsEnsureAtLeast, num(a[0]), num(a[1]))
		case "ensure_exactly":
			p.emit(BsEnsureExactly, num(a[0]))
		case "integer", "binary":
			code := uint32(BsInteger)
			if name == "binary" {
				code = BsBinary
			}
			p.emit(code, num(a[0]), flags(a[1]), num(a[2]), num(a[3]))
			p.emitArg(f, a[4], where)
		case "skip":
			p.emit(BsSkip, num(a[0]))
		case "get_tail":
			p.emit(BsGetTail, num(a[0]), num(a[1]))
			p.emitArg(f, a[2], where)
		case "=:=":
			p.emit(BsEqual, num(a[1]), p.layoutInt(a[2].Val))
		}
		i += need
	}
	p.img.Code[count] = uint32(len(p.img.Code) - count - 1)
}

// structFields finds an Elixir struct's fields in their order, which inspect
// writes them in, in what the module's __info__(:struct) answers, a literal
// list of maps each with its field, and adds them to the image's Structs.
// __info__/1 itself is not packed.
func (p *packer) structFields(f *beam.File) error {
	fn := p.funcs[fnKey{f.Module, "__info__", 1}]
	if fn == nil {
		return nil
	}
	label := int64(-1)
	for _, in := range fn.fn.Instrs {
		if in.Op != beam.OpSelectVal || len(in.Args) != 3 {
			continue
		}
		l := in.Args[2].List
		for i := 0; i+1 < len(l); i += 2 {
			if l[i].Kind == beam.ArgAtom && f.Atoms[l[i].Val] == "struct" {
				label = l[i+1].Val
			}
		}
	}
	var lit *beam.Term
	at := false
	for _, in := range fn.fn.Instrs {
		if in.Op == beam.OpLabel {
			at = in.Args[0].Val == label
			continue
		}
		if at && in.Op == beam.OpMove && in.Args[0].Kind == beam.ArgLiteral {
			lit = &f.Literals[in.Args[0].Val]
			break
		}
	}
	if lit == nil || lit.Kind != beam.TermList {
		return nil // no struct, __info__(struct) being nil
	}
	fields := beam.Term{Kind: beam.TermList}
	for _, m := range lit.Elems {
		for i := 0; m.Kind == beam.TermMap && i+1 < len(m.Elems); i += 2 {
			if m.Elems[i].Kind == beam.TermAtom && m.Elems[i].Atom == "field" {
				fields.Elems = append(fields.Elems, m.Elems[i+1])
			}
		}
	}
	t, err := p.layoutTerm(fields)
	if err != nil {
		return fmt.Errorf("%s: the struct's fields: %w", f.Name, err)
	}
	p.img.Structs = append(p.img.Structs, Atom(p.atom(f.Module)), t)
	return nil
}
