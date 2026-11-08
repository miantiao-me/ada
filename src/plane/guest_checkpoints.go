package plane

import (
	"crypto/rand"
	"math"
	"slices"

	"github.com/MoeForge/moejs/bytecode"
)

var finalizerBinding = "$adaFinalizers_" + rand.Text()
var promiseSettlementBinding = "$adaPromiseSettlement_" + rand.Text()

// A freshly entered frame can reuse stack slots from the previous call.
// Suspension saves those slots even when the compiler has not written them.
func clearReusedFrameRegisters(fn *bytecode.Function) *bytecode.Function {
	if !fn.Async && !fn.Generator || fn.Kind == bytecode.KindModule {
		return fn
	}
	first := int(fn.NumParams)
	if fn.HasRest {
		first++
	}
	if fn.HasArguments {
		first++
	}
	if first >= int(fn.NumRegs) {
		return fn
	}
	var prefix []uint32
	for start := first; start < int(fn.NumRegs); {
		count := min(int(fn.NumRegs)-start, math.MaxUint8)
		prefix = append(prefix, bytecode.EncodeABC(bytecode.UndefRange, uint8(start), uint8(count), 0))
		start += count
	}
	if len(fn.Code)+len(prefix) >= 1<<bytecode.PCBits {
		return fn
	}
	adapted := *fn
	adapted.Code = append(prefix, fn.Code...)
	adapted.LineTable = slices.Clone(fn.LineTable)
	adapted.Handlers = slices.Clone(fn.Handlers)
	shift := uint32(len(prefix))
	for i := range adapted.LineTable {
		adapted.LineTable[i].PC += shift
	}
	for i := range adapted.Handlers {
		h := &adapted.Handlers[i]
		h.Start += shift
		h.End += shift
		h.Handler += shift
	}
	return &adapted
}

// Queue cleanup jobs before Await appends its continuation. Dispatch host
// observers after calls and settlements, while the guest is still in the
// job that caused them. Existing branch targets still name the same sites.
func addGuestCheckpoints(fn *bytecode.Function, observePromises bool) *bytecode.Function {
	if !fn.Async && !observePromises || fn.NumRegs >= math.MaxUint8 || len(fn.Consts) >= math.MaxUint16-1 || fn.ICCount >= math.MaxUint16-1 {
		return fn
	}
	scratch := uint8(fn.NumRegs)
	releaseModes := finalizerReleaseModes(fn)
	var adapted *bytecode.Function
	previous := bytecode.Jmp
	for pc := 0; pc < len(fn.Code); {
		word := fn.Code[pc]
		op := bytecode.Op(word)
		before := previous
		previous = op
		at := pc
		pc += 1 + op.ExtraWords()
		mode, release := releaseModes[at]
		if !release {
			switch op {
			case bytecode.Await:
			case bytecode.AsyncReturn, bytecode.AsyncThrow,
				bytecode.Call, bytecode.CallSpread, bytecode.CallEval, bytecode.ApplyArguments,
				bytecode.New, bytecode.NewSpread, bytecode.SuperCall, bytecode.SuperCallSpread:
				if !observePromises {
					continue
				}
			default:
				continue
			}
		}
		start := len(fn.Code)
		if adapted != nil {
			start = len(adapted.Code)
		}
		instruction := fn.Code[at:pc]
		end := start + len(instruction) + 5
		if op == bytecode.Await {
			mode = bytecode.DecodeA(word) + 1
		}
		clearMode := release || op == bytecode.Await && mode != bytecode.DecodeB(word)
		if clearMode {
			end++
		}
		if end-pc > math.MaxInt16 || end >= 1<<bytecode.PCBits {
			continue
		}
		if adapted == nil {
			copy := *fn
			adapted = &copy
			adapted.Code = slices.Clone(fn.Code)
			adapted.Handlers = slices.Clone(fn.Handlers)
			adapted.LineTable = slices.Clone(fn.LineTable)
			adapted.Consts = append(slices.Clone(fn.Consts), bytecode.Const{
				Kind: bytecode.ConstString, Str: finalizerBinding, IsASCII: true, Key: true,
			}, bytecode.Const{
				Kind: bytecode.ConstString, Str: promiseSettlementBinding, IsASCII: true, Key: true,
			})
			adapted.ICCount += 2
			adapted.NumRegs += 2
		}
		adapted.Code[at] = bytecode.EncodeAsBx(bytecode.Jmp, 0, int16(start-(at+1)))
		// The jump replaced the entire instruction, including any payload words.
		for i := at + 1; i < pc; i++ {
			adapted.Code[i] = bytecode.EncodeAsBx(bytecode.Jmp, 0, 0)
		}
		key, ic := uint32(len(fn.Consts)), fn.ICCount
		line, col := fn.Position(uint32(at))
		position := bytecode.LineEntry{Line: int32(line), Col: int32(col)}
		if op != bytecode.Await {
			if !release {
				key++
				ic++
			}
			position.PC = uint32(start)
			adapted.LineTable = append(adapted.LineTable, position)
			adapted.Code = append(adapted.Code, instruction...)
		}
		// A synthetic Call at the guest's source position would confuse
		// MoeJS's pairing of call instructions with source expressions.
		adapted.LineTable = append(adapted.LineTable, bytecode.LineEntry{PC: uint32(len(adapted.Code))})
		if clearMode {
			count := uint8(1)
			if op == bytecode.Await && !fn.Generator && before != bytecode.AsyncIterNext && before != bytecode.AsyncIterClose && bytecode.DecodeB(word) < mode {
				// The compiler allocates a source await's two registers on
				// top of the current locals. The rest of the frame above
				// them contains only temporaries from earlier expressions.
				count = uint8(fn.NumRegs) - mode
			}
			adapted.Code = append(adapted.Code, bytecode.EncodeABC(bytecode.UndefRange, mode, count, 0))
		}
		skip := int16(1)
		if op != bytecode.Await {
			skip = int16(pc - (end - 2))
		}
		adapted.Code = append(adapted.Code,
			bytecode.EncodeABC(bytecode.GetGlobalOrUndef, scratch, 0, 0),
			key|ic<<16,
			bytecode.EncodeAsBx(bytecode.JmpNullish, scratch, skip),
			bytecode.EncodeABC(bytecode.Call, scratch, 0, bytecode.CallUndefThis),
		)
		if op == bytecode.Await {
			position.PC = uint32(len(adapted.Code))
			adapted.LineTable = append(adapted.LineTable, position)
			adapted.Code = append(adapted.Code, instruction...)
		}
		adapted.Code = append(adapted.Code, bytecode.EncodeAsBx(bytecode.Jmp, 0, int16(pc-end)))
		for _, handler := range fn.Handlers {
			if handler.Start <= uint32(at) && uint32(at) < handler.End {
				handler.Start, handler.End = uint32(start), uint32(end)
				adapted.Handlers = append(adapted.Handlers, handler)
			}
		}
	}
	if adapted != nil {
		return adapted
	}
	return fn
}

// Before an await, a run of writes can retire values one at a time. Inspect
// the run backward to clear the stale mode only where the remaining code
// reaches the await without reading the old contents of that register.
func finalizerReleaseModes(fn *bytecode.Function) map[int]uint8 {
	if !fn.Async {
		return nil
	}
	var releases map[int]uint8
	var stores []int
	for pc := 0; pc < len(fn.Code); {
		at := pc
		word := fn.Code[at]
		op := bytecode.Op(word)
		pc += 1 + op.ExtraWords()
		if literalRegisterWrite(op) {
			stores = append(stores, at)
			continue
		}
		switch op {
		case bytecode.Move, bytecode.SetEnv, bytecode.SetEnvW,
			bytecode.SetProp, bytecode.SetPropSloppy, bytecode.SetElem, bytecode.SetElemSloppy,
			bytecode.DelProp, bytecode.DelPropSloppy, bytecode.DelElem, bytecode.DelElemSloppy,
			bytecode.SetGlobal, bytecode.SetGlobalRef, bytecode.SetGlobalSloppy, bytecode.SetGlobalVar:
			stores = append(stores, at)
			continue
		case bytecode.Await:
			mode := bytecode.DecodeA(word) + 1
			if len(stores) > 2 && mode != bytecode.DecodeB(word) {
				last := fn.Code[stores[len(stores)-1]]
				if literalRegisterWrite(bytecode.Op(last)) && bytecode.DecodeA(last)+1 == mode {
					if releases == nil {
						releases = make(map[int]uint8)
					}
					for i := len(stores) - 2; i >= 0; i-- {
						store := stores[i]
						releases[store] = mode
						if readsOnReleasePath(fn, store, int(mode)) {
							break
						}
					}
				}
			}
		}
		stores = stores[:0]
	}
	return releases
}

func literalRegisterWrite(op bytecode.Op) bool {
	switch op {
	case bytecode.LoadNull, bytecode.LoadUndef, bytecode.LoadInt, bytecode.LoadTrue, bytecode.LoadFalse, bytecode.LoadConst:
		return true
	}
	return false
}

func readsOnReleasePath(fn *bytecode.Function, at, mode int) bool {
	word := fn.Code[at]
	op := bytecode.Op(word)
	if literalRegisterWrite(op) {
		return false
	}
	if op == bytecode.Move {
		return int(bytecode.DecodeB(word)) == mode
	}
	for _, handler := range fn.Handlers {
		if handler.Start <= uint32(at) && uint32(at) < handler.End && bytecode.Op(fn.Code[handler.Handler]) != bytecode.AsyncThrow {
			return true
		}
	}
	var extra uint32
	if op.ExtraWords() > 0 {
		extra = fn.Code[at+1]
	}
	mentionsMode := false
	known := bytecode.RegisterSpans(op, word, extra, func(reg int, count int) {
		mentionsMode = mentionsMode || reg <= mode && mode < reg+count
	})
	return mentionsMode || !known
}
