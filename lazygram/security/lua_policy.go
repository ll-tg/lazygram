package security

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	lua "github.com/yuin/gopher-lua"
)

type LuaRouteDecision struct {
	Allow    bool
	Handler  string
	Priority int
}
type LuaRateDecision struct {
	Allow  bool
	Bucket string
	Cost   int
}
type LuaMiddlewareDecision struct {
	Allow  bool
	Reason string
	Tags   []string
}
type luaVM struct {
	state   *lua.LState
	mu      sync.Mutex
	version uint64
}
type LuaPolicyManager struct {
	mu       sync.RWMutex
	active   *luaVM
	version  uint64
	MaxBytes int
	Timeout  time.Duration
}

func NewLuaPolicyManager() *LuaPolicyManager {
	return &LuaPolicyManager{MaxBytes: 1 << 20, Timeout: 100 * time.Millisecond}
}
func (m *LuaPolicyManager) Reload(ctx context.Context, source []byte) error {
	if len(source) == 0 {
		return fmt.Errorf("Lua policy is empty")
	}
	if m.MaxBytes > 0 && len(source) > m.MaxBytes {
		return fmt.Errorf("Lua policy exceeds size limit")
	}
	reloadTimeout := m.Timeout
	if reloadTimeout <= 0 {
		reloadTimeout = 100 * time.Millisecond
	}
	reloadCtx, cancel := context.WithTimeout(ctx, reloadTimeout)
	defer cancel()
	st := lua.NewState()
	st.SetContext(reloadCtx)
	for _, name := range []string{"os", "io", "package", "debug", "dofile", "loadfile", "require"} {
		st.SetGlobal(name, lua.LNil)
	}
	if err := st.DoString(string(source)); err != nil {
		st.Close()
		return fmt.Errorf("Lua policy compile: %w", err)
	}
	m.mu.Lock()
	m.version++
	candidate := &luaVM{state: st, version: m.version}
	old := m.active
	m.active = candidate
	m.mu.Unlock()
	if old != nil {
		old.mu.Lock()
		old.state.Close()
		old.mu.Unlock()
	}
	return nil
}
func (m *LuaPolicyManager) ReloadFile(ctx context.Context, path string) error {
	source, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return m.Reload(ctx, source)
}
func (m *LuaPolicyManager) Close() {
	m.mu.Lock()
	old := m.active
	m.active = nil
	m.mu.Unlock()
	if old != nil {
		old.mu.Lock()
		old.state.Close()
		old.mu.Unlock()
	}
}
func (m *LuaPolicyManager) withFunction(ctx context.Context, name string, input map[string]any) (lua.LValue, error) {
	m.mu.RLock()
	vm := m.active
	if vm == nil {
		m.mu.RUnlock()
		return lua.LNil, nil
	}
	vm.mu.Lock()
	defer vm.mu.Unlock()
	defer m.mu.RUnlock()
	fn := vm.state.GetGlobal(name)
	if fn == lua.LNil || fn.Type() != lua.LTFunction {
		return lua.LNil, nil
	}
	hookTimeout := m.Timeout
	if hookTimeout <= 0 {
		hookTimeout = 100 * time.Millisecond
	}
	hookCtx, cancel := context.WithTimeout(ctx, hookTimeout)
	defer cancel()
	vm.state.SetContext(hookCtx)
	if err := vm.state.CallByParam(lua.P{Fn: fn, NRet: 1, Protect: true}, toLua(vm.state, input)); err != nil {
		return nil, err
	}
	out := vm.state.Get(-1)
	vm.state.Pop(1)
	return out, nil
}
func (m *LuaPolicyManager) Transform(ctx context.Context, payload []byte) ([]byte, error) {
	var input any
	if err := json.Unmarshal(payload, &input); err != nil {
		return nil, err
	}
	out, err := m.withFunction(ctx, "transform", asMap(input))
	if err != nil {
		return nil, fmt.Errorf("Lua transform: %w", err)
	}
	if out == lua.LNil {
		return payload, nil
	}
	value, conversionErr := fromLuaChecked(out)
	if conversionErr != nil {
		return nil, fmt.Errorf("Lua transform output: %w", conversionErr)
	}
	return json.Marshal(value)
}
func (m *LuaPolicyManager) Route(ctx context.Context, payload []byte) (LuaRouteDecision, error) {
	var input any
	if err := json.Unmarshal(payload, &input); err != nil {
		return LuaRouteDecision{}, err
	}
	out, err := m.withFunction(ctx, "route", asMap(input))
	if err != nil {
		return LuaRouteDecision{}, fmt.Errorf("Lua route: %w", err)
	}
	d := LuaRouteDecision{Allow: true}
	if out == lua.LNil {
		return d, nil
	}
	if table, ok := out.(*lua.LTable); ok {
		if v := table.RawGetString("allow"); v != lua.LNil {
			d.Allow = lua.LVAsBool(v)
		}
		if v := table.RawGetString("handler"); v != lua.LNil {
			d.Handler = v.String()
		}
		if v := table.RawGetString("priority"); v != lua.LNil {
			d.Priority = int(lua.LVAsNumber(v))
		}
	}
	return d, nil
}
func (m *LuaPolicyManager) Authorize(ctx context.Context, principal, cap string, payload []byte) (bool, error) {
	input := map[string]any{"principal": principal, "capability": cap}
	var raw any
	_ = json.Unmarshal(payload, &raw)
	input["update"] = raw
	out, err := m.withFunction(ctx, "authorize", input)
	if err != nil {
		return false, fmt.Errorf("Lua authorize: %w", err)
	}
	if out == lua.LNil {
		return true, nil
	}
	return lua.LVAsBool(out), nil
}
func (m *LuaPolicyManager) Rate(ctx context.Context, payload []byte) (LuaRateDecision, error) {
	var raw any
	_ = json.Unmarshal(payload, &raw)
	out, err := m.withFunction(ctx, "rate", map[string]any{"update": raw})
	if err != nil {
		return LuaRateDecision{}, fmt.Errorf("Lua rate: %w", err)
	}
	d := LuaRateDecision{Allow: true, Cost: 1}
	if table, ok := out.(*lua.LTable); ok {
		if v := table.RawGetString("allow"); v != lua.LNil {
			d.Allow = lua.LVAsBool(v)
		}
		if v := table.RawGetString("bucket"); v != lua.LNil {
			d.Bucket = v.String()
		}
		if v := table.RawGetString("cost"); v != lua.LNil {
			d.Cost = int(lua.LVAsNumber(v))
		}
	}
	return d, nil
}

// Middleware runs an optional before_update(update) hook. It can narrow
// admission and attach bounded diagnostic tags, but cannot bypass Go checks.
func (m *LuaPolicyManager) Middleware(ctx context.Context, payload []byte) (LuaMiddlewareDecision, error) {
	var raw any
	if err := json.Unmarshal(payload, &raw); err != nil {
		return LuaMiddlewareDecision{}, err
	}
	out, err := m.withFunction(ctx, "before_update", asMap(raw))
	if err != nil {
		return LuaMiddlewareDecision{}, fmt.Errorf("Lua middleware: %w", err)
	}
	d := LuaMiddlewareDecision{Allow: true}
	if table, ok := out.(*lua.LTable); ok {
		if v := table.RawGetString("allow"); v != lua.LNil {
			d.Allow = lua.LVAsBool(v)
		}
		if v := table.RawGetString("reason"); v != lua.LNil {
			d.Reason = truncatePolicyString(v.String(), 256)
		}
		if v := table.RawGetString("tags"); v != lua.LNil {
			converted, conversionErr := fromLuaChecked(v)
			if conversionErr != nil {
				return LuaMiddlewareDecision{}, fmt.Errorf("Lua middleware tags: %w", conversionErr)
			}
			if tags, ok := converted.([]any); ok {
				for _, tag := range tags {
					if len(d.Tags) >= 16 {
						break
					}
					value := truncatePolicyString(fmt.Sprint(tag), 64)
					if value != "" {
						d.Tags = append(d.Tags, value)
					}
				}
			}
		}
	}
	return d, nil
}

// RenderRichMessage evaluates render_rich(input) and returns a JSON object.
// Telegram/API validation remains authoritative in Go at the send boundary.
func (m *LuaPolicyManager) RenderRichMessage(ctx context.Context, input []byte) ([]byte, error) {
	var raw any
	if err := json.Unmarshal(input, &raw); err != nil {
		return nil, err
	}
	out, err := m.withFunction(ctx, "render_rich", asMap(raw))
	if err != nil {
		return nil, fmt.Errorf("Lua rich renderer: %w", err)
	}
	if out == lua.LNil {
		return input, nil
	}
	value, conversionErr := fromLuaChecked(out)
	if conversionErr != nil {
		return nil, fmt.Errorf("Lua rich renderer output: %w", conversionErr)
	}
	if _, ok := value.(map[string]any); !ok {
		return nil, fmt.Errorf("Lua rich renderer must return a table/object")
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("Lua rich renderer output: %w", err)
	}
	if len(encoded) > 256<<10 {
		return nil, fmt.Errorf("Lua rich renderer output exceeds 256 KiB")
	}
	return encoded, nil
}

// FeatureEnabled evaluates feature_enabled(name, context). A missing hook
// means disabled, so feature rollout is explicit and fail-closed.
func (m *LuaPolicyManager) FeatureEnabled(ctx context.Context, name string, contextValue map[string]any) (bool, error) {
	if strings.TrimSpace(name) == "" || len(name) > 128 {
		return false, fmt.Errorf("invalid feature name")
	}
	out, err := m.withFunction(ctx, "feature_enabled", map[string]any{"name": name, "context": contextValue})
	if err != nil {
		return false, fmt.Errorf("Lua feature flag: %w", err)
	}
	if out == lua.LNil {
		return false, nil
	}
	return lua.LVAsBool(out), nil
}

func truncatePolicyString(value string, max int) string {
	if max <= 0 || len(value) <= max {
		return value
	}
	return value[:max]
}
func toLua(L *lua.LState, v any) lua.LValue {
	switch x := v.(type) {
	case nil:
		return lua.LNil
	case bool:
		return lua.LBool(x)
	case string:
		return lua.LString(x)
	case float64:
		return lua.LNumber(x)
	case int:
		return lua.LNumber(x)
	case int64:
		return lua.LNumber(x)
	case []any:
		t := L.NewTable()
		for i, e := range x {
			t.RawSetInt(i+1, toLua(L, e))
		}
		return t
	case map[string]any:
		t := L.NewTable()
		for k, e := range x {
			t.RawSetString(k, toLua(L, e))
		}
		return t
	default:
		return lua.LString(fmt.Sprint(x))
	}
}
func fromLuaChecked(v lua.LValue) (any, error) {
	nodes := 0
	return fromLuaBounded(v, map[*lua.LTable]bool{}, 0, &nodes)
}

const (
	maxLuaConversionDepth = 64
	maxLuaConversionNodes = 100_000
)

func fromLuaBounded(v lua.LValue, seen map[*lua.LTable]bool, depth int, nodes *int) (any, error) {
	if depth > maxLuaConversionDepth {
		return nil, fmt.Errorf("conversion depth exceeds %d", maxLuaConversionDepth)
	}
	if *nodes >= maxLuaConversionNodes {
		return nil, fmt.Errorf("conversion node limit exceeds %d", maxLuaConversionNodes)
	}
	(*nodes)++
	switch x := v.(type) {
	case *lua.LTable:
		if seen[x] {
			return nil, fmt.Errorf("cyclic table")
		}
		seen[x] = true
		defer delete(seen, x)
		if x.Len() > 0 {
			length := x.Len()
			if length > maxLuaConversionNodes {
				return nil, fmt.Errorf("table length exceeds %d", maxLuaConversionNodes)
			}
			array := make([]any, length)
			numericOnly := true
			for i := 1; i <= length; i++ {
				converted, err := fromLuaBounded(x.RawGetInt(i), seen, depth+1, nodes)
				if err != nil {
					return nil, err
				}
				array[i-1] = converted
			}
			x.ForEach(func(k, _ lua.LValue) {
				if _, ok := k.(lua.LNumber); !ok {
					numericOnly = false
				}
			})
			if numericOnly {
				return array, nil
			}
		}
		out := map[string]any{}
		max := x.Len()
		if max > maxLuaConversionNodes {
			return nil, fmt.Errorf("table length exceeds %d", maxLuaConversionNodes)
		}
		for i := 1; i <= max; i++ {
			converted, err := fromLuaBounded(x.RawGetInt(i), seen, depth+1, nodes)
			if err != nil {
				return nil, err
			}
			out[fmt.Sprint(i)] = converted
		}
		var conversionErr error
		x.ForEach(func(k, val lua.LValue) {
			if conversionErr != nil {
				return
			}
			if _, ok := k.(lua.LNumber); !ok {
				var converted any
				converted, conversionErr = fromLuaBounded(val, seen, depth+1, nodes)
				if conversionErr == nil {
					out[k.String()] = converted
				}
			}
		})
		if conversionErr != nil {
			return nil, conversionErr
		}
		return out, nil
	case *lua.LNilType:
		return nil, nil
	case lua.LBool:
		return bool(x), nil
	case lua.LString:
		return string(x), nil
	case lua.LNumber:
		return float64(x), nil
	default:
		return strings.TrimSpace(x.String()), nil
	}
}
func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{"value": v}
}
