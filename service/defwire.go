package service

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/flintwillow-software/opennavi/tool"
)

// tool.Schema keeps its JSON document in an unexported field, so the default
// encoder would render an operation's input schema as `{}` and drop the
// contract that makes the declaration useful. These two helpers flatten a
// tool.Def to and from a JSON shape that carries the schema as its raw
// document, so an Operation's Def survives the wire intact.

// defWire mirrors tool.Def field-for-field with the input schema as raw JSON.
type defWire struct {
	Name             string          `json:"name"`
	Description      string          `json:"description,omitempty"`
	InputSchema      json.RawMessage `json:"input_schema"`
	OutputFormat     string          `json:"output_format,omitempty"`
	Access           tool.ToolAccess `json:"access"`
	Timeout          time.Duration   `json:"timeout,omitempty"`
	Recovery         string          `json:"recovery,omitempty"`
	Mode             tool.ToolMode   `json:"mode,omitempty"`
	Tags             []string        `json:"tags,omitempty"`
	Version          string          `json:"version,omitempty"`
	PromptSnippet    string          `json:"prompt_snippet,omitempty"`
	PromptGuidelines []string        `json:"prompt_guidelines,omitempty"`
	SourceInfo       tool.SourceInfo `json:"source_info"`
}

// opWire is the wire form of an Operation: a name, its declared kind, and a
// flattened Def. The kind rides the wire so the welcome's declaration tells a
// consumer which operations stream (ADR 0063 decision 1).
type opWire struct {
	Name string  `json:"name"`
	Kind OpKind  `json:"kind,omitempty"`
	Def  defWire `json:"def"`
}

// MarshalJSON renders an Operation with its Def flattened and the input schema
// as its raw JSON document.
func (o Operation) MarshalJSON() ([]byte, error) {
	return json.Marshal(opWire{
		Name: o.Name,
		Kind: o.Kind,
		Def: defWire{
			Name:             o.Def.Name,
			Description:      o.Def.Description,
			InputSchema:      o.Def.InputSchema.Raw(),
			OutputFormat:     o.Def.OutputFormat,
			Access:           o.Def.Access,
			Timeout:          o.Def.Timeout,
			Recovery:         o.Def.Recovery,
			Mode:             o.Def.Mode,
			Tags:             o.Def.Tags,
			Version:          o.Def.Version,
			PromptSnippet:    o.Def.PromptSnippet,
			PromptGuidelines: o.Def.PromptGuidelines,
			SourceInfo:       o.Def.SourceInfo,
		},
	})
}

// UnmarshalJSON rebuilds an Operation, reparsing the raw schema into a
// tool.Schema.
func (o *Operation) UnmarshalJSON(b []byte) error {
	var w opWire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	schema, err := tool.ParseSchema(w.Def.InputSchema)
	if err != nil {
		return fmt.Errorf("service: operation %q input schema: %w", w.Name, err)
	}
	*o = Operation{
		Name: w.Name,
		Kind: w.Kind,
		Def: tool.Def{
			Name:             w.Def.Name,
			Description:      w.Def.Description,
			InputSchema:      schema,
			OutputFormat:     w.Def.OutputFormat,
			Access:           w.Def.Access,
			Timeout:          w.Def.Timeout,
			Recovery:         w.Def.Recovery,
			Mode:             w.Def.Mode,
			Tags:             w.Def.Tags,
			Version:          w.Def.Version,
			PromptSnippet:    w.Def.PromptSnippet,
			PromptGuidelines: w.Def.PromptGuidelines,
			SourceInfo:       w.Def.SourceInfo,
		},
	}
	return nil
}
