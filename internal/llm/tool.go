package llm

import (
	"context"
	"encoding/json"
)

// maxToolRounds bounds the client-tool loop. The Ask handler has its own
// four-search cap; this is the outer backstop for a model that keeps calling
// show_images or another tool.
const maxToolRounds = 8

// ToolDef is one client tool offered to the model. Schema is the JSON Schema
// object (type, properties, required, additionalProperties). Each provider
// translates the same definition into its own wire shape.
type ToolDef struct {
	Name        string
	Description string
	Schema      map[string]any
}

// ToolImage is one image attached to a tool result, with the candidate ID it
// belongs to. The label matters when some thumbnails fail to download: Claude
// must still know which image is img_1 and which is img_2.
type ToolImage struct {
	Image
	Label string
}

// ToolResult is what the backend returns to the model after it executes a tool.
// Images is used only by providers whose native tool result accepts image
// blocks (Claude); the Responses client sends Text only.
type ToolResult struct {
	Text    string
	Images  []ToolImage
	IsError bool
}

// ToolExecutor runs one native tool call. includeImages is true only for
// providers that can put images in a tool result; the executor uses it to avoid
// downloading thumbnails that the other providers would discard.
type ToolExecutor func(ctx context.Context, name string, input json.RawMessage, includeImages bool) ToolResult

// ToolStreamer is what /api/ask needs from a model client: Claude and Responses
// both satisfy it. The images follow the prompt in the same user message, in
// slice order, which is the order the reader captured them. The client offers
// tools to the model, runs each call through exec, and sends the results back
// until the model answers or the loop budget runs out; nil tools and exec mean
// no client tools. onSearch(true) says a server-side web search or fetch
// started, onSearch(false) that its results arrived and the model is working on
// the answer. onText and onSearch may be nil.
type ToolStreamer interface {
	StreamWithTools(ctx context.Context, prompt string, images []Image, tools []ToolDef, exec ToolExecutor, onText func(string), onSearch func(bool)) Result
}
