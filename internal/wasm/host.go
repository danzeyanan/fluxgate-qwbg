package wasm

import (
	"context"
	"crypto/rand"
	"fmt"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

const hostModuleName = "./qoder_auth_wasm_bg.js"

// Fixed wasm-bindgen slab indices: 0..1023 empty, 1024=undefined, 1025=null, 1026=true, 1027=false.
const (
	idxUndefined = 1024
	idxNull      = 1025
	idxTrue      = 1026
	idxFalse     = 1027
	idxDynamic   = 1028
)

type slabKey struct{}

type jsUndefined struct{}
type jsNull struct{}
type jsGlobal struct{}
type jsCrypto struct{}

// memView represents a live Uint8Array view into WASM linear memory [ptr : ptr+length].
type memView struct {
	ptr uint32
	len uint32
}

// kvMap represents a JS Map populated by requestresult_headers.
type kvMap struct {
	entries map[string]string
}

// slabState holds the per-instance wasm-bindgen externref/heap table.
// Each pooled WASM module instance owns a private slabState, so execution requires zero mutexes.
type slabState struct {
	objects   []any
	freeLinks []int // parallel free-list index when slot holds a freed slot
	firstFree int
	nowFunc   func() time.Time
}

func newSlabState(nowFunc func() time.Time) *slabState {
	if nowFunc == nil {
		nowFunc = time.Now
	}
	s := &slabState{
		objects:   make([]any, idxDynamic, idxDynamic+128),
		freeLinks: make([]int, idxDynamic, idxDynamic+128),
		firstFree: idxDynamic,
		nowFunc:   nowFunc,
	}
	for i := range idxUndefined {
		s.objects[i] = jsUndefined{}
	}
	s.objects[idxUndefined] = jsUndefined{}
	s.objects[idxNull] = jsNull{}
	s.objects[idxTrue] = true
	s.objects[idxFalse] = false
	return s
}

func (s *slabState) get(idx int) any {
	if idx < 0 || idx >= len(s.objects) {
		return jsUndefined{}
	}
	v := s.objects[idx]
	if v == nil {
		return jsUndefined{}
	}
	return v
}

func (s *slabState) push(val any) int {
	if val == nil {
		return idxUndefined
	}
	if _, ok := val.(jsUndefined); ok {
		return idxUndefined
	}
	if s.firstFree == len(s.objects) {
		next := len(s.objects) + 1
		s.objects = append(s.objects, nil)
		s.freeLinks = append(s.freeLinks, next)
	}
	idx := s.firstFree
	s.firstFree = s.freeLinks[idx]
	s.objects[idx] = val
	return idx
}

func (s *slabState) take(idx int) any {
	val := s.get(idx)
	if idx >= idxDynamic && idx < len(s.objects) {
		s.objects[idx] = nil
		s.freeLinks[idx] = s.firstFree
		s.firstFree = idx
	}
	return val
}

func withSlab(ctx context.Context, s *slabState) context.Context {
	return context.WithValue(ctx, slabKey{}, s)
}

func mustSlab(ctx context.Context) *slabState {
	s, _ := ctx.Value(slabKey{}).(*slabState)
	return s
}

func readWasmString(mod api.Module, ptr, length uint32) string {
	if length == 0 {
		return ""
	}
	b, ok := mod.Memory().Read(ptr, length)
	if !ok {
		return ""
	}
	return string(b)
}

func registerHostModule(ctx context.Context, rt wazero.Runtime) (wazero.CompiledModule, error) {
	b := rt.NewHostModuleBuilder(hostModuleName)
	i32 := api.ValueTypeI32
	f64 := api.ValueTypeF64

	def := func(name string, params, results []api.ValueType, fn api.GoModuleFunc) {
		b.NewFunctionBuilder().WithGoModuleFunction(fn, params, results).Export(name)
	}

	guard := func(ctx context.Context, mod api.Module, s *slabState, err error) {
		if err == nil {
			return
		}
		errIdx := s.push(err)
		if exp := mod.ExportedFunction("__wbindgen_export"); exp != nil {
			_, _ = exp.Call(ctx, api.EncodeI32(int32(errIdx)))
		}
	}

	def("__wbindgen_object_drop_ref", []api.ValueType{i32}, nil, func(ctx context.Context, _ api.Module, stack []uint64) {
		mustSlab(ctx).take(int(api.DecodeI32(stack[0])))
	})

	def("__wbindgen_object_clone_ref", []api.ValueType{i32}, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		s := mustSlab(ctx)
		stack[0] = api.EncodeI32(int32(s.push(s.get(int(api.DecodeI32(stack[0]))))))
	})

	def("__wbindgen_cast_0000000000000001", []api.ValueType{i32, i32}, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		s := mustSlab(ctx)
		ptr := uint32(api.DecodeI32(stack[0]))
		ln := uint32(api.DecodeI32(stack[1]))
		stack[0] = api.EncodeI32(int32(s.push(memView{ptr: ptr, len: ln})))
	})

	def("__wbindgen_cast_0000000000000002", []api.ValueType{i32, i32}, []api.ValueType{i32}, func(ctx context.Context, mod api.Module, stack []uint64) {
		s := mustSlab(ctx)
		str := readWasmString(mod, uint32(api.DecodeI32(stack[0])), uint32(api.DecodeI32(stack[1])))
		stack[0] = api.EncodeI32(int32(s.push(str)))
	})

	def("__wbg_set_08463b1df38a7e29", []api.ValueType{i32, i32, i32}, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		s := mustSlab(ctx)
		mapIdx := int(api.DecodeI32(stack[0]))
		k := fmt.Sprint(s.get(int(api.DecodeI32(stack[1]))))
		v := fmt.Sprint(s.get(int(api.DecodeI32(stack[2]))))
		if m, ok := s.get(mapIdx).(*kvMap); ok {
			m.entries[k] = v
		}
		stack[0] = api.EncodeI32(int32(s.push(s.get(mapIdx))))
	})

	def("__wbg_getRandomValues_d49329ff89a07af1", []api.ValueType{i32, i32}, nil, func(ctx context.Context, mod api.Module, stack []uint64) {
		s := mustSlab(ctx)
		ptr := uint32(api.DecodeI32(stack[0]))
		ln := uint32(api.DecodeI32(stack[1]))
		if ln == 0 {
			return
		}
		dst, ok := mod.Memory().Read(ptr, ln)
		if !ok {
			guard(ctx, mod, s, fmt.Errorf("wasm memory out of bounds in getRandomValues"))
			return
		}
		if _, err := rand.Read(dst); err != nil {
			guard(ctx, mod, s, err)
		}
	})

	def("__wbg_getRandomValues_c44a50d8cfdaebeb", []api.ValueType{i32, i32}, nil, func(ctx context.Context, mod api.Module, stack []uint64) {
		s := mustSlab(ctx)
		target := s.get(int(api.DecodeI32(stack[1])))
		switch buf := target.(type) {
		case []byte:
			if _, err := rand.Read(buf); err != nil {
				guard(ctx, mod, s, err)
			}
		case memView:
			if buf.len == 0 {
				return
			}
			dst, ok := mod.Memory().Read(buf.ptr, buf.len)
			if !ok {
				guard(ctx, mod, s, fmt.Errorf("wasm memory out of bounds in getRandomValues view"))
				return
			}
			if _, err := rand.Read(dst); err != nil {
				guard(ctx, mod, s, err)
			}
		default:
			guard(ctx, mod, s, fmt.Errorf("unsupported buffer type %T in getRandomValues", target))
		}
	})

	def("__wbg_randomFillSync_6c25eac9869eb53c", []api.ValueType{i32, i32}, nil, func(ctx context.Context, mod api.Module, stack []uint64) {
		s := mustSlab(ctx)
		target := s.take(int(api.DecodeI32(stack[1])))
		switch buf := target.(type) {
		case []byte:
			if _, err := rand.Read(buf); err != nil {
				guard(ctx, mod, s, err)
			}
		case memView:
			if buf.len == 0 {
				return
			}
			dst, ok := mod.Memory().Read(buf.ptr, buf.len)
			if !ok {
				guard(ctx, mod, s, fmt.Errorf("wasm memory out of bounds in randomFillSync"))
				return
			}
			if _, err := rand.Read(dst); err != nil {
				guard(ctx, mod, s, err)
			}
		}
	})

	def("__wbg_new_99cabae501c0a8a0", nil, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		s := mustSlab(ctx)
		stack[0] = api.EncodeI32(int32(s.push(&kvMap{entries: make(map[string]string, 24)})))
	})

	def("__wbg_now_88621c9c9a4f3ffc", nil, []api.ValueType{f64}, func(ctx context.Context, _ api.Module, stack []uint64) {
		s := mustSlab(ctx)
		stack[0] = api.EncodeF64(float64(s.nowFunc().UnixMilli()))
	})

	def("__wbg_crypto_38df2bab126b63dc", []api.ValueType{i32}, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		s := mustSlab(ctx)
		if _, ok := s.get(int(api.DecodeI32(stack[0]))).(jsGlobal); ok {
			stack[0] = api.EncodeI32(int32(s.push(jsCrypto{})))
			return
		}
		stack[0] = api.EncodeI32(idxUndefined)
	})

	def("__wbg_msCrypto_bd5a034af96bcba6", []api.ValueType{i32}, []api.ValueType{i32}, func(_ context.Context, _ api.Module, stack []uint64) {
		stack[0] = api.EncodeI32(idxUndefined)
	})

	// Return undefined for Node.js process detection so Rust getrandom cleanly takes the WebCrypto fast path.
	def("__wbg_process_44c7a14e11e9f69e", []api.ValueType{i32}, []api.ValueType{i32}, func(_ context.Context, _ api.Module, stack []uint64) {
		stack[0] = api.EncodeI32(idxUndefined)
	})
	def("__wbg_versions_276b2795b1c6a219", []api.ValueType{i32}, []api.ValueType{i32}, func(_ context.Context, _ api.Module, stack []uint64) {
		stack[0] = api.EncodeI32(idxUndefined)
	})
	def("__wbg_node_84ea875411254db1", []api.ValueType{i32}, []api.ValueType{i32}, func(_ context.Context, _ api.Module, stack []uint64) {
		stack[0] = api.EncodeI32(idxUndefined)
	})
	def("__wbg_require_b4edbdcf3e2a1ef0", nil, []api.ValueType{i32}, func(_ context.Context, _ api.Module, stack []uint64) {
		stack[0] = api.EncodeI32(idxUndefined)
	})
	def("__wbg_call_d578befcc3145dee", []api.ValueType{i32, i32, i32}, []api.ValueType{i32}, func(_ context.Context, _ api.Module, stack []uint64) {
		stack[0] = api.EncodeI32(idxUndefined)
	})

	def("__wbg_new_with_length_9cedd08484b73942", []api.ValueType{i32}, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		s := mustSlab(ctx)
		ln := uint32(api.DecodeI32(stack[0]))
		stack[0] = api.EncodeI32(int32(s.push(make([]byte, ln))))
	})

	def("__wbg_length_0c32cb8543c8e4c8", []api.ValueType{i32}, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		s := mustSlab(ctx)
		switch v := s.get(int(api.DecodeI32(stack[0]))).(type) {
		case []byte:
			stack[0] = api.EncodeI32(int32(len(v)))
		case memView:
			stack[0] = api.EncodeI32(int32(v.len))
		default:
			stack[0] = 0
		}
	})

	def("__wbg_prototypesetcall_3e05eb9545565046", []api.ValueType{i32, i32, i32}, nil, func(ctx context.Context, mod api.Module, stack []uint64) {
		s := mustSlab(ctx)
		dstPtr := uint32(api.DecodeI32(stack[0]))
		dstLen := uint32(api.DecodeI32(stack[1]))
		src := s.get(int(api.DecodeI32(stack[2])))
		if b, ok := src.([]byte); ok {
			n := min(uint32(len(b)), dstLen)
			_ = mod.Memory().Write(dstPtr, b[:n])
		}
	})

	def("__wbg_subarray_0f98d3fb634508ad", []api.ValueType{i32, i32, i32}, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		s := mustSlab(ctx)
		target := s.get(int(api.DecodeI32(stack[0])))
		start := uint32(api.DecodeI32(stack[1]))
		end := uint32(api.DecodeI32(stack[2]))
		switch v := target.(type) {
		case []byte:
			st := min(start, uint32(len(v)))
			en := max(st, min(end, uint32(len(v))))
			stack[0] = api.EncodeI32(int32(s.push(v[st:en])))
		case memView:
			st := min(start, v.len)
			en := max(st, min(end, v.len))
			stack[0] = api.EncodeI32(int32(s.push(memView{ptr: v.ptr + st, len: en - st})))
		default:
			stack[0] = api.EncodeI32(idxUndefined)
		}
	})

	def("__wbg_static_accessor_GLOBAL_THIS_a1248013d790bf5f", nil, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		stack[0] = api.EncodeI32(int32(mustSlab(ctx).push(jsGlobal{})))
	})
	def("__wbg_static_accessor_SELF_24f78b6d23f286ea", nil, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		stack[0] = api.EncodeI32(int32(mustSlab(ctx).push(jsGlobal{})))
	})
	def("__wbg_static_accessor_GLOBAL_f2e0f995a21329ff", nil, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		stack[0] = api.EncodeI32(int32(mustSlab(ctx).push(jsGlobal{})))
	})
	def("__wbg_static_accessor_WINDOW_59fd959c540fe405", nil, []api.ValueType{i32}, func(_ context.Context, _ api.Module, stack []uint64) {
		stack[0] = 0
	})

	def("__wbg___wbindgen_throw_81fc77679af83bc6", []api.ValueType{i32, i32}, nil, func(_ context.Context, mod api.Module, stack []uint64) {
		msg := readWasmString(mod, uint32(api.DecodeI32(stack[0])), uint32(api.DecodeI32(stack[1])))
		panic("wasm-bindgen throw: " + msg)
	})

	def("__wbg_Error_2e59b1b37a9a34c3", []api.ValueType{i32, i32}, []api.ValueType{i32}, func(ctx context.Context, mod api.Module, stack []uint64) {
		s := mustSlab(ctx)
		msg := readWasmString(mod, uint32(api.DecodeI32(stack[0])), uint32(api.DecodeI32(stack[1])))
		stack[0] = api.EncodeI32(int32(s.push(fmt.Errorf("%s", msg))))
	})

	def("__wbg___wbindgen_is_object_40c5a80572e8f9d3", []api.ValueType{i32}, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		v := mustSlab(ctx).get(int(api.DecodeI32(stack[0])))
		switch v.(type) {
		case jsGlobal, jsCrypto, *kvMap, []byte, memView, error:
			stack[0] = 1
		default:
			stack[0] = 0
		}
	})

	def("__wbg___wbindgen_is_string_b29b5c5a8065ba1a", []api.ValueType{i32}, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		if _, ok := mustSlab(ctx).get(int(api.DecodeI32(stack[0]))).(string); ok {
			stack[0] = 1
		} else {
			stack[0] = 0
		}
	})

	def("__wbg___wbindgen_is_function_49868bde5eb1e745", []api.ValueType{i32}, []api.ValueType{i32}, func(_ context.Context, _ api.Module, stack []uint64) {
		stack[0] = 0
	})

	def("__wbg___wbindgen_is_undefined_c0cca72b82b86f4d", []api.ValueType{i32}, []api.ValueType{i32}, func(ctx context.Context, _ api.Module, stack []uint64) {
		if _, ok := mustSlab(ctx).get(int(api.DecodeI32(stack[0]))).(jsUndefined); ok {
			stack[0] = 1
		} else {
			stack[0] = 0
		}
	})

	compiled, err := b.Compile(ctx)
	if err != nil {
		return nil, err
	}
	_, err = rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig())
	if err != nil {
		return nil, err
	}
	return compiled, nil
}
