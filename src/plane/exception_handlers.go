package plane

import (
	"crypto/rand"
	"math"
	"slices"

	"github.com/MoeForge/moejs/bytecode"
)

var exceptionBinding = "$adaException_" + rand.Text()

// Adapt exceptions before guest catch bindings are initialized and before
// they leave a guest frame, including callbacks invoked by native promises.
func (c resourceCompiler) adaptExceptionHandlers(fn *bytecode.Function) *bytecode.Function {
	if fn == nil {
		return nil
	}
	fn = clearReusedFrameRegisters(fn)
	abrupt := exceptionExit(fn)
	fn = addGuestCheckpoints(fn, c.observePromises)
	adapted := *fn
	var children []*bytecode.Function
	for i, child := range fn.Children {
		adapted := c.adaptExceptionHandlers(child)
		if adapted != child {
			if children == nil {
				children = slices.Clone(fn.Children)
			}
			children[i] = adapted
		}
	}
	if children != nil {
		adapted.Children = children
	}
	const propagationWords = 8
	if len(fn.Consts) > math.MaxUint16 || fn.ICCount > math.MaxUint16 || len(fn.Code)+propagationWords >= 1<<bytecode.PCBits {
		if children == nil {
			return fn
		}
		return &adapted
	}

	adapted.Consts = append(slices.Clone(fn.Consts), bytecode.Const{
		Kind: bytecode.ConstString, Str: exceptionBinding, IsASCII: true, Key: true,
	})
	adapted.ICCount++
	adapted.NumRegs = max(fn.NumRegs, 3)
	adapterCall := [...]uint32{
		bytecode.EncodeABC(bytecode.GetGlobalOrUndef, 0, 0, 0),
		uint32(len(fn.Consts)) | fn.ICCount<<16,
		// The process-wide compiler can also serve a plain MoeJS realm.
		bytecode.EncodeAsBx(bytecode.JmpNullish, 0, 1),
		bytecode.EncodeABC(bytecode.Call, 0, 1, bytecode.CallUndefThis),
	}
	code := slices.Clone(fn.Code)
	handlers := slices.Clone(fn.Handlers)
	trampolines := make(map[[2]uint32]uint32)
	for i, handler := range fn.Handlers {
		reg := uint32(handler.Reg)
		if handler.Kind == bytecode.HandlerFinally {
			reg++ // The first finally register holds the completion kind.
		}
		key := [2]uint32{handler.Handler, reg}
		if existing, ok := trampolines[key]; ok {
			handlers[i].Handler = existing
			continue
		}
		const restoreWords = 4
		const normalWords = 4 + len(adapterCall) + 1 + restoreWords
		target := int(handler.Handler) - (len(code) + normalWords)
		if target < math.MinInt16 || reg > math.MaxUint8 || len(code)+normalWords+len(abrupt)+propagationWords >= 1<<bytecode.PCBits {
			continue
		}
		trampolines[key] = uint32(len(code))
		handlers[i].Handler = uint32(len(code))
		// Stash two live registers in a temporary environment. This uses
		// the same scratch registers regardless of the function's width.
		code = append(code,
			bytecode.EncodeABx(bytecode.PushEnv, 0, 2),
			bytecode.EncodeABC(bytecode.SetEnv, 0, 0, 0),
			bytecode.EncodeABC(bytecode.SetEnv, 2, 0, 1),
			bytecode.EncodeABC(bytecode.Move, 2, uint8(reg), 0),
		)
		code = append(code, adapterCall[:]...)
		code = append(code,
			bytecode.EncodeAsBx(bytecode.JmpT, 0, restoreWords),
			bytecode.EncodeABC(bytecode.GetEnv0, 0, 0, 0),
			bytecode.EncodeABC(bytecode.GetEnv0, 2, 0, 1),
			bytecode.EncodeABC(bytecode.PopEnv, 0, 0, 0),
			bytecode.EncodeAsBx(bytecode.Jmp, 0, int16(target)),
		)
		code = append(code, abrupt...)
	}
	handlers = append(handlers, bytecode.Handler{
		End: uint32(len(fn.Code)), Handler: uint32(len(code)), Kind: bytecode.HandlerCatch, Reg: 2,
	})
	code = append(code, adapterCall[:]...)
	if fn.Async || fn.Generator {
		code = append(code, bytecode.EncodeABC(bytecode.Throw, 2, 0, 0))
	} else {
		code = append(code, abrupt...)
	}
	adapted.Code, adapted.Handlers = code, handlers
	// The exception adapter has no guest call site.
	adapted.LineTable = append(slices.Clone(fn.LineTable), bytecode.LineEntry{PC: uint32(len(fn.Code))})
	bytecode.MarkOverlapCalls(&adapted)
	return &adapted
}

func exceptionExit(fn *bytecode.Function) []uint32 {
	rethrow := bytecode.EncodeABC(bytecode.Throw, 2, 0, 0)
	if fn.Async && !fn.Generator {
		for _, handler := range fn.Handlers {
			word := fn.Code[handler.Handler]
			if bytecode.Op(word) != bytecode.AsyncThrow {
				continue
			}
			state := uint8(word >> 16)
			result := uint8(1)
			if state == result {
				result = 2
			}
			code := []uint32{
				bytecode.EncodeAsBx(bytecode.JmpTypeofIs, 0, 2),
				uint32(bytecode.TypeObject),
				rethrow,
				bytecode.EncodeABC(bytecode.Move, result, 0, 0),
			}
			if state == 0 || state == 2 {
				code = append(code, bytecode.EncodeABC(bytecode.GetEnv0, state, 0, state/2))
			}
			return append(code,
				bytecode.EncodeABC(bytecode.PopEnv, 0, 0, 0),
				bytecode.EncodeABC(bytecode.AsyncReturn, result, state, 0),
				bytecode.EncodeABC(bytecode.Ret, result, 0, 0),
			)
		}
	}
	return []uint32{
		bytecode.EncodeAsBx(bytecode.JmpTypeofIs, 0, 2),
		uint32(bytecode.TypeObject),
		rethrow,
		bytecode.EncodeABC(bytecode.RetUndef, 0, 0, 0),
	}
}
