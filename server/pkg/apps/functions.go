package apps

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"
)

// ToolClass classifies the side-effect level of an underlying tool call.
type ToolClass string

const (
	ClassRead  ToolClass = "read"
	ClassWrite ToolClass = "write"
	ClassAdmin ToolClass = "admin"
)

const (
	MaxAppFunctions  = 32
	MaxAppParams     = 16
	MaxArgsBytes     = 16 * 1024
	DefaultMaxLength = 1000
	MaxAppHTMLBytes  = 2 * 1024 * 1024
	MaxAppName       = 80
	MaxAppDesc       = 500
)

var (
	reIdentName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	reSlugName  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// IsToolClass reports whether s is a recognized ToolClass ("read", "write", or "admin").
func IsToolClass(s string) bool {
	return s == string(ClassRead) || s == string(ClassWrite) || s == string(ClassAdmin)
}

// ClassRank orders tool classes by increasing side-effect severity.
func ClassRank(c ToolClass) int {
	switch c {
	case ClassRead:
		return 0
	case ClassWrite:
		return 1
	case ClassAdmin:
		return 2
	default:
		return 1
	}
}

// AppParam declares one typed, bounded parameter that an App page may supply to a data function.
type AppParam struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Enum        []any    `json:"enum,omitempty"`
	Default     any      `json:"default,omitempty"`
	Required    bool     `json:"required,omitempty"`
	MaxLength   *float64 `json:"max_length,omitempty"`
	Minimum     *float64 `json:"minimum,omitempty"`
	Maximum     *float64 `json:"maximum,omitempty"`
}

// AppFunction declares one named data function bound to an underlying Gateway/MCP tool.
type AppFunction struct {
	Name        string              `json:"name"`
	Description string              `json:"description"`
	Integration string              `json:"integration"`
	Tool        string              `json:"tool"`
	Args        map[string]any      `json:"args"`
	Params      map[string]AppParam `json:"params"`
	Class       ToolClass           `json:"class,omitempty"`
}

// AppFunctionError indicates an invalid App function manifest or invalid runtime parameter binding.
type AppFunctionError struct {
	Message string
}

func (e *AppFunctionError) Error() string { return e.Message }

func fnErr(format string, args ...any) error {
	return &AppFunctionError{Message: fmt.Sprintf(format, args...)}
}

// ParseAppFunctions validates a raw JSON-decoded function list (or typed slice) into AppFunctions.
func ParseAppFunctions(raw any) ([]AppFunction, error) {
	if raw == nil {
		return []AppFunction{}, nil
	}
	// Normalize through JSON so typed slices and generic []any share one validation path.
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, fnErr("functions must be JSON-serializable")
	}
	var items []any
	if err := json.Unmarshal(b, &items); err != nil {
		return nil, fnErr("functions must be an array")
	}
	if len(items) > MaxAppFunctions {
		return nil, fnErr("at most %d functions are allowed", MaxAppFunctions)
	}

	seen := make(map[string]struct{}, len(items))
	out := make([]AppFunction, 0, len(items))

	for i, rawItem := range items {
		obj, ok := rawItem.(map[string]any)
		if !ok {
			return nil, fnErr("function #%d must be an object", i+1)
		}
		name, _ := obj["name"].(string)
		if !reIdentName.MatchString(name) {
			return nil, fnErr("function name %q must match %s", name, reIdentName.String())
		}
		if _, dup := seen[name]; dup {
			return nil, fnErr("duplicate function name %q", name)
		}
		seen[name] = struct{}{}

		integration, _ := obj["integration"].(string)
		if !reSlugName.MatchString(integration) {
			return nil, fnErr("%s: integration must be a valid slug", name)
		}
		tool, _ := obj["tool"].(string)
		tool = strings.TrimSpace(tool)
		if tool == "" || len(tool) > 128 {
			return nil, fnErr("%s: tool name is required", name)
		}

		args := map[string]any{}
		if rawArgs, exists := obj["args"]; exists && rawArgs != nil {
			m, ok := rawArgs.(map[string]any)
			if !ok {
				return nil, fnErr("%s: args must be a JSON object", name)
			}
			argsBytes, err := json.Marshal(m)
			if err != nil || len(argsBytes) > MaxArgsBytes {
				return nil, fnErr("%s: args exceeds %d bytes", name, MaxArgsBytes)
			}
			args = m
		}

		params := map[string]AppParam{}
		if rawParams, exists := obj["params"]; exists && rawParams != nil {
			pm, ok := rawParams.(map[string]any)
			if !ok {
				return nil, fnErr("%s: params must be an object", name)
			}
			if len(pm) > MaxAppParams {
				return nil, fnErr("%s: at most %d parameters are allowed", name, MaxAppParams)
			}
			for pname, praw := range pm {
				parsed, err := parseParam(name, pname, praw)
				if err != nil {
					return nil, err
				}
				params[pname] = parsed
			}
		}

		referenced := make(map[string]struct{})
		collectPlaceholders(args, referenced)
		for used := range referenced {
			if _, ok := params[used]; !ok {
				return nil, fnErr("%s: args references undeclared parameter %q", name, used)
			}
		}

		var declared ToolClass
		if rawClass, exists := obj["class"]; exists && rawClass != nil {
			s, ok := rawClass.(string)
			if !ok || !IsToolClass(s) {
				return nil, fnErr("%s: class must be read, write or admin", name)
			}
			declared = ToolClass(s)
		}

		desc, _ := obj["description"].(string)
		if len(desc) > MaxAppDesc {
			desc = desc[:MaxAppDesc]
		}

		out = append(out, AppFunction{
			Name:        name,
			Description: desc,
			Integration: integration,
			Tool:        tool,
			Args:        args,
			Params:      params,
			Class:       declared,
		})
	}
	return out, nil
}

func parseParam(fnName, paramName string, raw any) (AppParam, error) {
	if !reIdentName.MatchString(paramName) {
		return AppParam{}, fnErr("%s: parameter name %q must match %s", fnName, paramName, reIdentName.String())
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return AppParam{}, fnErr("%s.%s: must be an object", fnName, paramName)
	}
	typ, _ := obj["type"].(string)
	switch typ {
	case "string", "number", "integer", "boolean":
	default:
		return AppParam{}, fnErr("%s.%s: type must be one of string, number, integer, boolean", fnName, paramName)
	}
	param := AppParam{Type: typ}
	if desc, ok := obj["description"].(string); ok {
		if len(desc) > MaxAppDesc {
			desc = desc[:MaxAppDesc]
		}
		param.Description = desc
	}
	if rawEnum, exists := obj["enum"]; exists && rawEnum != nil {
		list, ok := rawEnum.([]any)
		if !ok || len(list) == 0 || len(list) > 200 {
			return AppParam{}, fnErr("%s.%s: enum must be a non-empty list of at most 200 values", fnName, paramName)
		}
		for _, v := range list {
			switch v.(type) {
			case string, float64:
			default:
				return AppParam{}, fnErr("%s.%s: enum values must be strings or numbers", fnName, paramName)
			}
		}
		param.Enum = list
	}
	if req, ok := obj["required"].(bool); ok && req {
		param.Required = true
	}
	if v, ok, err := optFloat(obj, "max_length", fnName, paramName); err != nil {
		return AppParam{}, err
	} else if ok {
		param.MaxLength = &v
	}
	if v, ok, err := optFloat(obj, "minimum", fnName, paramName); err != nil {
		return AppParam{}, err
	} else if ok {
		param.Minimum = &v
	}
	if v, ok, err := optFloat(obj, "maximum", fnName, paramName); err != nil {
		return AppParam{}, err
	} else if ok {
		param.Maximum = &v
	}
	if def, exists := obj["default"]; exists && def != nil {
		checked, err := checkParamValue(fmt.Sprintf("%s.%s", fnName, paramName), param, def)
		if err != nil {
			return AppParam{}, err
		}
		param.Default = checked
	}
	return param, nil
}

func optFloat(obj map[string]any, key, fnName, paramName string) (float64, bool, error) {
	raw, exists := obj[key]
	if !exists || raw == nil {
		return 0, false, nil
	}
	v, ok := raw.(float64)
	if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false, fnErr("%s.%s: %s must be a number", fnName, paramName, key)
	}
	return v, true, nil
}

func placeholderName(v any) (string, bool) {
	m, ok := v.(map[string]any)
	if !ok || len(m) != 1 {
		return "", false
	}
	name, ok := m["$param"].(string)
	return name, ok
}

func collectPlaceholders(v any, out map[string]struct{}) {
	if name, ok := placeholderName(v); ok {
		out[name] = struct{}{}
		return
	}
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			collectPlaceholders(item, out)
		}
	case map[string]any:
		for _, item := range x {
			collectPlaceholders(item, out)
		}
	}
}

// AppFunctionClass computes the effective ToolClass of fn given its underlying tool's class and raw name.
// A declared class may refine (strengthen) any tool, and may lower only the raw "api" tool.
func AppFunctionClass(fn AppFunction, toolClass ToolClass, rawToolName string) ToolClass {
	if !IsToolClass(string(toolClass)) {
		toolClass = ClassWrite
	}
	if fn.Class == "" {
		return toolClass
	}
	if rawToolName == "api" {
		return fn.Class
	}
	if ClassRank(fn.Class) >= ClassRank(toolClass) {
		return fn.Class
	}
	return toolClass
}

// WeakerDeclaration reports whether fn declares a weaker class than allowed for the underlying tool.
func WeakerDeclaration(fn AppFunction, toolClass ToolClass, rawToolName string) bool {
	if fn.Class == "" || rawToolName == "api" {
		return false
	}
	return ClassRank(fn.Class) < ClassRank(toolClass)
}

func checkParamValue(label string, param AppParam, raw any) (any, error) {
	switch param.Type {
	case "boolean":
		b, ok := raw.(bool)
		if !ok {
			return nil, fnErr("%s must be a boolean", label)
		}
		return b, nil
	case "string":
		s, ok := raw.(string)
		if !ok {
			return nil, fnErr("%s must be a string", label)
		}
		maxLen := DefaultMaxLength
		if param.MaxLength != nil {
			maxLen = int(*param.MaxLength)
		}
		if len([]rune(s)) > maxLen {
			return nil, fnErr("%s is longer than %d characters", label, maxLen)
		}
		if len(param.Enum) > 0 && !enumContains(param.Enum, s) {
			return nil, fnErr("%s must be one of %s", label, formatEnum(param.Enum))
		}
		return s, nil
	case "number", "integer":
		num, ok := toFloat64(raw)
		if !ok || math.IsNaN(num) || math.IsInf(num, 0) {
			return nil, fnErr("%s must be a number", label)
		}
		if param.Type == "integer" && math.Trunc(num) != num {
			return nil, fnErr("%s must be an integer", label)
		}
		if param.Minimum != nil && num < *param.Minimum {
			return nil, fnErr("%s must be at least %v", label, *param.Minimum)
		}
		if param.Maximum != nil && num > *param.Maximum {
			return nil, fnErr("%s must be at most %v", label, *param.Maximum)
		}
		if len(param.Enum) > 0 && !enumContains(param.Enum, num) {
			return nil, fnErr("%s must be one of %s", label, formatEnum(param.Enum))
		}
		if param.Type == "integer" {
			return int64(num), nil
		}
		return num, nil
	default:
		return nil, fnErr("%s has unsupported type %q", label, param.Type)
	}
}

func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func enumContains(enum []any, val any) bool {
	for _, candidate := range enum {
		switch v := val.(type) {
		case string:
			if cs, ok := candidate.(string); ok && cs == v {
				return true
			}
		case float64:
			if cn, ok := toFloat64(candidate); ok && cn == v {
				return true
			}
		}
	}
	return false
}

func formatEnum(enum []any) string {
	parts := make([]string, 0, len(enum))
	for _, e := range enum {
		parts = append(parts, fmt.Sprint(e))
	}
	return strings.Join(parts, ", ")
}

type omitSentinel struct{}

// BindAppFunction validates runtime parameters against fn.Params and substitutes
// every {"$param": "<name>"} placeholder in fn.Args. Omitted optional parameters drop
// their object key or array slot. Unknown parameters are rejected.
func BindAppFunction(fn AppFunction, given map[string]any) (map[string]any, error) {
	if given == nil {
		given = map[string]any{}
	}
	for k := range given {
		if _, exists := fn.Params[k]; !exists {
			return nil, fnErr("%s has no parameter %q", fn.Name, k)
		}
	}
	bound := make(map[string]any, len(fn.Params))
	for name, param := range fn.Params {
		val, provided := given[name]
		if !provided || val == nil {
			if param.Default != nil {
				bound[name] = param.Default
			} else if param.Required {
				return nil, fnErr("%s: parameter %q is required", fn.Name, name)
			}
			continue
		}
		checked, err := checkParamValue(fmt.Sprintf("%s.%s", fn.Name, name), param, val)
		if err != nil {
			return nil, err
		}
		bound[name] = checked
	}

	var fill func(any) any
	fill = func(v any) any {
		if name, ok := placeholderName(v); ok {
			if val, exists := bound[name]; exists {
				return val
			}
			return omitSentinel{}
		}
		switch x := v.(type) {
		case []any:
			out := make([]any, 0, len(x))
			for _, item := range x {
				filled := fill(item)
				if _, omitted := filled.(omitSentinel); !omitted {
					out = append(out, filled)
				}
			}
			return out
		case map[string]any:
			out := make(map[string]any, len(x))
			for k, item := range x {
				filled := fill(item)
				if _, omitted := filled.(omitSentinel); !omitted {
					out[k] = filled
				}
			}
			return out
		default:
			return v
		}
	}

	res, ok := fill(fn.Args).(map[string]any)
	if !ok {
		return map[string]any{}, nil
	}
	return res, nil
}
