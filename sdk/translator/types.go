// Package translator provides types and functions for converting chat requests and responses between different schemas.
package translator

import "context"

// RequestTransform converts a request payload from a source schema to a target schema.
// A non-nil error is a request-scoped refusal. Registry.Register stores it on
// RequestEnvelope.Err so executors can reject the request before calling upstream.
// TranslateRequest still returns only the body for legacy callers.
type RequestTransform func(model string, rawJSON []byte, stream bool) ([]byte, error)

// RequestEnvelopeTransform translates a request while preserving request-scoped metadata.
type RequestEnvelopeTransform func(ctx context.Context, req RequestEnvelope) RequestEnvelope

// RequestDocTransform translates a request into an in-place *ojson.Doc without
// forcing an intermediate full-body serialization. Returning a nil Doc indicates
// that req.Body requires no changes and may be reused without copying.
type RequestDocTransform func(ctx context.Context, req RequestEnvelope) RequestDocEnvelope

// ResponseStreamTransform is a function type that converts a streaming response from a source schema to a target schema.
// It takes a context, the model name, the raw JSON of the original and converted requests, the raw JSON of the current response chunk, and an optional parameter.
// It returns a slice of byte chunks containing the converted streaming response.
type ResponseStreamTransform func(ctx context.Context, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte

// ResponseNonStreamTransform is a function type that converts a non-streaming response from a source schema to a target schema.
// It takes a context, the model name, the raw JSON of the original and converted requests, the raw JSON of the response, and an optional parameter.
// It returns the converted response as a single byte slice.
type ResponseNonStreamTransform func(ctx context.Context, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) []byte

// ResponseTokenCountTransform is a function type that transforms a token count from a source format to a target format.
// It takes a context and the token count as an int64, and returns the transformed token count as bytes.
type ResponseTokenCountTransform func(ctx context.Context, count int64) []byte

// ResponseTransform is a struct that groups together the functions for transforming streaming and non-streaming responses,
// as well as token counts.
type ResponseTransform struct {
	// Stream is the function for transforming streaming responses.
	Stream ResponseStreamTransform
	// NonStream is the function for transforming non-streaming responses.
	NonStream ResponseNonStreamTransform
	// TokenCount is the function for transforming token counts.
	TokenCount ResponseTokenCountTransform
}
