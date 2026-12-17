package agentloop

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// validateJSONSchema validates a JSON object value against the subset of JSON Schema
// commonly returned by MCP tool definitions. Unsupported keywords are ignored.
func validateJSONSchema(raw json.RawMessage, args map[string]any) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var schema any
	if err := json.Unmarshal([]byte(trimmed), &schema); err != nil {
		return fmt.Errorf("invalid tool input schema: %v", err)
	}
	return validateSchemaNode(schema, schema, args, "$", 0)
}

func validateSchemaNode(root any, node any, value any, path string, depth int) error {
	if depth > 32 {
		return fmt.Errorf("%s: schema reference nesting is too deep", path)
	}
	if b, ok := node.(bool); ok {
		if !b {
			return fmt.Errorf("%s is not allowed", path)
		}
		return nil
	}
	schema, ok := node.(map[string]any)
	if !ok {
		return nil
	}
	if ref, ok := schema["$ref"].(string); ok {
		resolved, ok := resolveLocalSchemaRef(root, ref)
		if !ok {
			return fmt.Errorf("%s: unresolved schema reference %q", path, ref)
		}
		if err := validateSchemaNode(root, resolved, value, path, depth+1); err != nil {
			return err
		}
	}

	if value == nil {
		if nullable, _ := schema["nullable"].(bool); nullable {
			return nil
		}
	}

	if rawTypes, ok := schema["type"]; ok {
		types := schemaTypeList(rawTypes)
		if len(types) > 0 && !matchesAnySchemaType(types, value) {
			return fmt.Errorf("%s must be %s", path, strings.Join(types, " or "))
		}
	}

	if enum, ok := schema["enum"].([]any); ok {
		found := false
		for _, candidate := range enum {
			if equalJSONValue(candidate, value) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%s must be one of the allowed values", path)
		}
	}
	if expected, ok := schema["const"]; ok && !equalJSONValue(expected, value) {
		return fmt.Errorf("%s must equal the required constant", path)
	}

	if allOf, ok := schema["allOf"].([]any); ok {
		for _, branch := range allOf {
			if err := validateSchemaNode(root, branch, value, path, depth+1); err != nil {
				return err
			}
		}
	}
	if anyOf, ok := schema["anyOf"].([]any); ok && len(anyOf) > 0 {
		matched := false
		for _, branch := range anyOf {
			if validateSchemaNode(root, branch, value, path, depth+1) == nil {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s does not match any allowed schema", path)
		}
	}
	if oneOf, ok := schema["oneOf"].([]any); ok && len(oneOf) > 0 {
		matches := 0
		for _, branch := range oneOf {
			if validateSchemaNode(root, branch, value, path, depth+1) == nil {
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("%s must match exactly one allowed schema", path)
		}
	}
	if notSchema, ok := schema["not"]; ok {
		if validateSchemaNode(root, notSchema, value, path, depth+1) == nil {
			return fmt.Errorf("%s matches a forbidden schema", path)
		}
	}

	switch v := value.(type) {
	case map[string]any:
		if err := validateObjectSchema(root, schema, v, path, depth); err != nil {
			return err
		}
	case []any:
		if err := validateArraySchema(root, schema, v, path, depth); err != nil {
			return err
		}
	case string:
		if err := validateStringSchema(schema, v, path); err != nil {
			return err
		}
	case float64, float32, int, int64, int32, json.Number:
		if err := validateNumberSchema(schema, v, path); err != nil {
			return err
		}
	}
	return nil
}

func validateObjectSchema(root any, schema map[string]any, obj map[string]any, path string, depth int) error {
	if required, ok := schema["required"].([]any); ok {
		for _, item := range required {
			key, _ := item.(string)
			if key == "" {
				continue
			}
			if _, exists := obj[key]; !exists {
				return fmt.Errorf("%s.%s is required", path, key)
			}
		}
	}
	properties, _ := schema["properties"].(map[string]any)
	patternProperties, _ := schema["patternProperties"].(map[string]any)
	objKeys := make([]string, 0, len(obj))
	for key := range obj {
		objKeys = append(objKeys, key)
	}
	slices.Sort(objKeys)
	patternKeys := make([]string, 0, len(patternProperties))
	for pattern := range patternProperties {
		patternKeys = append(patternKeys, pattern)
	}
	slices.Sort(patternKeys)
	for _, key := range objKeys {
		value := obj[key]
		if propSchema, ok := properties[key]; ok {
			if err := validateSchemaNode(root, propSchema, value, path+"."+key, depth+1); err != nil {
				return err
			}
			continue
		}
		matchedPattern := false
		for _, pattern := range patternKeys {
			propSchema := patternProperties[pattern]
			re, err := regexp.Compile(pattern)
			if err != nil || !re.MatchString(key) {
				continue
			}
			matchedPattern = true
			if err := validateSchemaNode(root, propSchema, value, path+"."+key, depth+1); err != nil {
				return err
			}
		}
		if matchedPattern {
			continue
		}
		if additional, exists := schema["additionalProperties"]; exists {
			if allow, ok := additional.(bool); ok {
				if !allow {
					return fmt.Errorf("%s.%s is not an allowed property", path, key)
				}
				continue
			}
			if err := validateSchemaNode(root, additional, value, path+"."+key, depth+1); err != nil {
				return err
			}
		}
	}
	if minProps, ok := schemaNumber(schema["minProperties"]); ok && float64(len(obj)) < minProps {
		return fmt.Errorf("%s must have at least %d properties", path, int(minProps))
	}
	if maxProps, ok := schemaNumber(schema["maxProperties"]); ok && float64(len(obj)) > maxProps {
		return fmt.Errorf("%s must have at most %d properties", path, int(maxProps))
	}
	return nil
}

func validateArraySchema(root any, schema map[string]any, arr []any, path string, depth int) error {
	if minItems, ok := schemaNumber(schema["minItems"]); ok && float64(len(arr)) < minItems {
		return fmt.Errorf("%s must have at least %d items", path, int(minItems))
	}
	if maxItems, ok := schemaNumber(schema["maxItems"]); ok && float64(len(arr)) > maxItems {
		return fmt.Errorf("%s must have at most %d items", path, int(maxItems))
	}
	prefixLen := 0
	if prefixItems, ok := schema["prefixItems"].([]any); ok {
		prefixLen = len(prefixItems)
		for i, itemSchema := range prefixItems {
			if i >= len(arr) {
				break
			}
			if err := validateSchemaNode(root, itemSchema, arr[i], fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
				return err
			}
		}
	}
	if items, exists := schema["items"]; exists {
		if tuple, ok := items.([]any); ok {
			for i, itemSchema := range tuple {
				if i >= len(arr) {
					break
				}
				if err := validateSchemaNode(root, itemSchema, arr[i], fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
					return err
				}
			}
		} else {
			for i := prefixLen; i < len(arr); i++ {
				if err := validateSchemaNode(root, items, arr[i], fmt.Sprintf("%s[%d]", path, i), depth+1); err != nil {
					return err
				}
			}
		}
	}
	if unique, _ := schema["uniqueItems"].(bool); unique {
		for i := 0; i < len(arr); i++ {
			for j := i + 1; j < len(arr); j++ {
				if equalJSONValue(arr[i], arr[j]) {
					return fmt.Errorf("%s items must be unique", path)
				}
			}
		}
	}
	return nil
}

func validateStringSchema(schema map[string]any, value, path string) error {
	runeLen := float64(len([]rune(value)))
	if minLen, ok := schemaNumber(schema["minLength"]); ok && runeLen < minLen {
		return fmt.Errorf("%s must be at least %d characters", path, int(minLen))
	}
	if maxLen, ok := schemaNumber(schema["maxLength"]); ok && runeLen > maxLen {
		return fmt.Errorf("%s must be at most %d characters", path, int(maxLen))
	}
	if pattern, ok := schema["pattern"].(string); ok && pattern != "" {
		re, err := regexp.Compile(pattern)
		if err == nil && !re.MatchString(value) {
			return fmt.Errorf("%s does not match the required pattern", path)
		}
	}
	return nil
}

func validateNumberSchema(schema map[string]any, value any, path string) error {
	num, ok := numberValue(value)
	if !ok {
		return nil
	}
	if min, ok := schemaNumber(schema["minimum"]); ok && num < min {
		return fmt.Errorf("%s must be >= %v", path, min)
	}
	if max, ok := schemaNumber(schema["maximum"]); ok && num > max {
		return fmt.Errorf("%s must be <= %v", path, max)
	}
	if min, ok := schemaNumber(schema["exclusiveMinimum"]); ok && num <= min {
		return fmt.Errorf("%s must be > %v", path, min)
	}
	if max, ok := schemaNumber(schema["exclusiveMaximum"]); ok && num >= max {
		return fmt.Errorf("%s must be < %v", path, max)
	}
	if multiple, ok := schemaNumber(schema["multipleOf"]); ok && multiple != 0 {
		quot := num / multiple
		if math.Abs(quot-math.Round(quot)) > 1e-9 {
			return fmt.Errorf("%s must be a multiple of %v", path, multiple)
		}
	}
	return nil
}

func resolveLocalSchemaRef(root any, ref string) (any, bool) {
	if !strings.HasPrefix(ref, "#/") && ref != "#" {
		return nil, false
	}
	if ref == "#" {
		return root, true
	}
	var current any = root
	for _, rawPart := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
		part := strings.ReplaceAll(strings.ReplaceAll(rawPart, "~1", "/"), "~0", "~")
		m, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = m[part]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

func schemaTypeList(raw any) []string {
	switch t := raw.(type) {
	case string:
		return []string{t}
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func matchesAnySchemaType(types []string, value any) bool {
	for _, typ := range types {
		if matchesSchemaType(typ, value) {
			return true
		}
	}
	return false
}

func matchesSchemaType(typ string, value any) bool {
	switch typ {
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "number":
		_, ok := numberValue(value)
		return ok
	case "integer":
		num, ok := numberValue(value)
		return ok && math.Trunc(num) == num
	case "null":
		return value == nil
	default:
		return true
	}
}

func numberValue(value any) (float64, bool) {
	switch n := value.(type) {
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
		f, err := strconv.ParseFloat(n.String(), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func schemaNumber(raw any) (float64, bool) {
	if raw == nil {
		return 0, false
	}
	return numberValue(raw)
}

func equalJSONValue(a, b any) bool {
	if an, ok := numberValue(a); ok {
		if bn, ok := numberValue(b); ok {
			return an == bn
		}
	}
	return reflect.DeepEqual(a, b)
}
