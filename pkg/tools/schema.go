package tools

// Typed JSON Schema for tool parameters (D57).
//
// The native tool-schema builder previously hardcoded Type:"string" for every
// parameter, so local models (Qwen/llama.cpp) obeyed the schema literally and
// serialized structured arguments — most visibly `edits` — as JSON STRINGS
// ("\"[{\\\"old_str\\\":...}]\""), which the runtime then rejected. Tools
// that know a parameter's real JSON type declare it via ParameterSchemas();
// the schema builder merges them over the string default. Zero import of
// pkg/agent: this is the tools-side vocabulary the builder translates.

// PropertySchema is one entry of a tool parameter's JSON Schema shape. The
// zero fields fall back to the builder's defaults (type string, the
// Parameters()/OptionalParameters() description).
type PropertySchema struct {
	// Type is the JSON Schema type name: "string", "integer", "number",
	// "boolean", "object", or "array".
	Type string `json:"type"`
	// Description overrides the tool's parameter description when non-empty.
	Description string `json:"description,omitempty"`
	// Items is the element schema of an array (required by OpenAI/llama.cpp
	// when Type == "array").
	Items *PropertySchema `json:"items,omitempty"`
	// Properties are the member schemas of an object.
	Properties map[string]PropertySchema `json:"properties,omitempty"`
	// Required lists required member keys of an object.
	Required []string `json:"required,omitempty"`
}

// ParameterSchemaProvider is the optional interface a tool implements to
// declare typed parameter schemas. Keys not present keep the default
// {type: "string", description: <Parameters description>}.
type ParameterSchemaProvider interface {
	ParameterSchemas() map[string]PropertySchema
}
