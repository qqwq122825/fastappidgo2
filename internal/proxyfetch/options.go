package proxyfetch

// ResponseMode specifies what completion means for the final HTTP response.
type ResponseMode string

const (
	// StatusOnly completes after the final response headers. No final response
	// body bytes are explicitly read; a valid 2xx status is success.
	StatusOnly ResponseMode = "status_only"
	// SampleBody preserves the legacy bounded 64KiB body read. Body failures
	// remain failures even if response headers already carried HTTP 200.
	SampleBody ResponseMode = "sample_body"
)

type VisitOptions struct {
	// NetworkDiagnostics enables bounded, credential-free socket/SOCKS metadata.
	NetworkDiagnostics bool
	// An empty ResponseMode defaults to StatusOnly in the options API. Legacy
	// Visit and VisitDetailed explicitly retain SampleBody compatibility.
	ResponseMode ResponseMode
}
