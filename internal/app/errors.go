package app

import (
	"errors"

	"qemu-manager/internal/qmerr"
)

// codeOf and errorMessage are the app -> API error mapping used by partial
// results (import). The HTTP layer uses qmerr.From directly for the error body.
func codeOf(err error) string {
	if err == nil {
		return ""
	}
	return qmerr.From(err).Code
}

func errorMessage(err error) string {
	if err == nil {
		return ""
	}
	var qe *qmerr.Error
	if errors.As(err, &qe) {
		return qe.Message
	}
	return err.Error()
}
