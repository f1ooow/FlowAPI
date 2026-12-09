package claude

import (
	"reflect"
	"slices"
)

// topLevelUnionKeys are the schema combinators Claude rejects at the top level
// of input_schema ("input_schema does not support oneOf, allOf, or anyOf at
// the top level").
var topLevelUnionKeys = []string{"oneOf", "anyOf", "allOf"}

func FunctionParametersToInputSchema(parameters any) map[string]any {
	params, _ := parameters.(map[string]any)
	schema := make(map[string]any, len(params)+2)
	for key, value := range params {
		schema[key] = value
	}
	flattenTopLevelUnion(schema)
	if schema["type"] == nil {
		schema["type"] = "object"
	}
	if schema["properties"] == nil {
		schema["properties"] = map[string]any{}
	}
	return schema
}

// flattenTopLevelUnion rewrites a schema whose top level has oneOf, anyOf, or
// allOf into a single object schema Claude accepts:
//   - properties from the top level and branches are merged; differing schemas
//     for the same property name become a nested anyOf of distinct schemas;
//   - required is the top-level required plus the intersection of branch
//     required for oneOf/anyOf and the union for allOf;
//   - the union keywords are removed, type becomes "object", and other
//     top-level keywords are preserved.
func flattenTopLevelUnion(schema map[string]any) {
	hasUnion := false
	for _, key := range topLevelUnionKeys {
		if _, exists := schema[key]; exists {
			hasUnion = true
			break
		}
	}
	if !hasUnion {
		return
	}

	mergedProps := map[string][]any{}
	addProps := func(raw any) {
		props, ok := raw.(map[string]any)
		if !ok {
			return
		}
		for name, propSchema := range props {
			existing := mergedProps[name]
			duplicate := false
			for _, prev := range existing {
				if reflect.DeepEqual(prev, propSchema) {
					duplicate = true
					break
				}
			}
			if !duplicate {
				mergedProps[name] = append(existing, propSchema)
			}
		}
	}

	addProps(schema["properties"])
	required := stringSlice(schema["required"])

	for _, key := range topLevelUnionKeys {
		rawBranches, exists := schema[key]
		if !exists {
			continue
		}
		branches := mapSlice(rawBranches)
		delete(schema, key)
		var branchReqs [][]string
		for _, branch := range branches {
			addProps(branch["properties"])
			branchReqs = append(branchReqs, stringSlice(branch["required"]))
		}
		if key == "allOf" {
			for _, reqs := range branchReqs {
				for _, r := range reqs {
					if !slices.Contains(required, r) {
						required = append(required, r)
					}
				}
			}
		} else if len(branchReqs) > 0 {
			common := branchReqs[0]
			for _, reqs := range branchReqs[1:] {
				filtered := common[:0]
				for _, r := range common {
					if slices.Contains(reqs, r) {
						filtered = append(filtered, r)
					}
				}
				common = filtered
			}
			for _, r := range common {
				if !slices.Contains(required, r) {
					required = append(required, r)
				}
			}
		}
	}

	outProps := make(map[string]any, len(mergedProps))
	for name, variants := range mergedProps {
		if len(variants) == 1 {
			outProps[name] = variants[0]
		} else {
			outProps[name] = map[string]any{"anyOf": variants}
		}
	}
	schema["type"] = "object"
	schema["properties"] = outProps
	if len(required) > 0 {
		schema["required"] = required
	} else {
		delete(schema, "required")
	}
}

func mapSlice(raw any) []map[string]any {
	switch typed := raw.(type) {
	case []map[string]any:
		return typed
	case []any:
		out := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func stringSlice(raw any) []string {
	switch typed := raw.(type) {
	case []string:
		return append([]string(nil), typed...)
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}
