package llm

// Image is one image attached to a prompt. Data is base64 without the
// "data:<media-type>;base64," prefix. The Messages API takes it as it is; the
// Responses client adds the prefix.
type Image struct {
	MediaType string
	Data      string
}
