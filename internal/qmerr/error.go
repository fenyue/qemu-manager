// Package qmerr defines the single error type shared by the manager packages so
// that the HTTP layer can map any business failure to a stable code/status pair.
package qmerr

import (
	"errors"
	"fmt"
)

// Error codes are part of the HTTP contract (design.md §9.1 and the importer
// specific codes in §5).
const (
	CodeInvalidJSON            = "invalid_json"
	CodeInvalidArgument        = "invalid_argument"
	CodeUnsupportedExtraArg    = "unsupported_extra_arg"
	CodeUnsupportedNetworkMode = "unsupported_network_mode"
	CodeLogTailTooLarge        = "log_tail_too_large"
	CodeTokenMissing           = "token_missing"
	CodeTokenInvalid           = "token_invalid"
	CodeDeleteForbidden        = "delete_forbidden"
	CodeAuthRequired           = "auth_required"
	CodeInvalidCredentials     = "invalid_credentials"
	CodeOriginForbidden        = "origin_forbidden"
	CodeHostForbidden          = "host_forbidden"
	CodeTooManyRequests        = "too_many_requests"
	CodeVNCUnavailable         = "vnc_unavailable"
	CodeNotFound               = "not_found"
	CodeNameConflict           = "name_conflict"
	CodeVMRunning              = "vm_running"
	CodeVMNotRunning           = "vm_not_running"
	CodeVMBlocked              = "vm_blocked"
	CodeExternalBusy           = "external_busy"
	CodeDuplicateUUID          = "duplicate_uuid"
	CodeDuplicateDisk          = "duplicate_disk"
	CodePortInUse              = "port_in_use"
	CodePortReserved           = "port_reserved"
	CodeVMBroken               = "vm_broken"
	CodeImportedDisksProtected = "imported_disks_protected"
	CodeDiskPathGuard          = "disk_path_guard"
	CodeQEMUNotFound           = "qemu_not_found"
	CodeFirmwareMissing        = "firmware_missing"
	CodeQEMUStartFailed        = "qemu_start_failed"
	CodeQEMUStopTimeout        = "qemu_stop_timeout"
	CodeQMPUnavailable         = "qmp_unavailable"
	CodeDisplayFailed          = "display_failed"
	CodeDiskSpace              = "disk_space"
	CodeInternal               = "internal"

	// Importer/lifecycle specifics named in design.md §5-§7.
	CodeUnsupportedBackend = "unsupported_backend"
	CodeUnsupportedArch    = "unsupported_arch"
	CodeUTMParseError      = "utm_parse_error"
	CodeInvalidUUID        = "invalid_uuid"
	CodeInvalidDiskPath    = "invalid_disk_path"
	CodeInvalidDiskFormat  = "invalid_disk_format"
	CodeInvalidPort        = "invalid_port"
	CodeVarsMissing        = "vars_missing"
	CodeKernelMissing      = "kernel_missing"
	CodeDiskMissing        = "disk_missing"
	CodeQMPError           = "qmp_error"
	CodeStoreCorrupt       = "store_corrupt"
)

// Error is a coded error. Code is stable and part of the HTTP contract, Message
// is user-facing Chinese text, HTTPStatus is the status the API layer must use.
type Error struct {
	Code       string         `json:"code"`
	Message    string         `json:"error"`
	HTTPStatus int            `json:"-"`
	Details    map[string]any `json:"details,omitempty"`
	Err        error          `json:"-"`
}

// New creates a coded error without a wrapped cause.
func New(code string, status int, msg string) *Error {
	return &Error{Code: code, Message: msg, HTTPStatus: status}
}

// Wrap creates a coded error that keeps the original cause for logs.
func Wrap(code string, status int, msg string, err error) *Error {
	return &Error{Code: code, Message: msg, HTTPStatus: status, Err: err}
}

// Error implements error.
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap exposes the cause to errors.Is/As.
func (e *Error) Unwrap() error { return e.Err }

// WithDetail adds one detail key and returns the same error for chaining.
func (e *Error) WithDetail(key string, value any) *Error {
	if e.Details == nil {
		e.Details = make(map[string]any, 2)
	}
	e.Details[key] = value
	return e
}

// From returns err as *Error, wrapping unknown errors as internal/500.
func From(err error) *Error {
	if err == nil {
		return nil
	}
	var qe *Error
	if errors.As(err, &qe) {
		return qe
	}
	return Wrap("internal", 500, "内部错误", err)
}

// IsCode reports whether err (or a wrapped error) carries the given code.
func IsCode(err error, code string) bool {
	var qe *Error
	if errors.As(err, &qe) {
		return qe.Code == code
	}
	return false
}
