// bil24_shims_wire.go holds the Bil24 wire-format aliases and forwarders of
// bil24_shims.go: result codes, the request and response envelope and the
// legacy ID translation. internal/adapters/bil24compat is the source of truth.
package httpserver

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/abhteam/arena_new/apps/backend/internal/adapters/bil24compat"
)

// ─── result codes (re-exported from the adapter package) ─────────────────────

// Bil24 wire result codes — re-exported from internal/adapters/bil24compat so
// existing in-package references and the #157 test suite continue to compile
// without churn. The adapter package is the source of truth.
const (
	// ResultCodeOK signals a successful command execution (Bil24 wire: 0).
	ResultCodeOK = bil24compat.ResultCodeOK
	// ResultCodeSessionExpired signals expired gateway session (feature #477).
	ResultCodeSessionExpired = bil24compat.ResultCodeSessionExpired
	// ResultCodeUserVisible signals a user-visible business failure
	// whose description is shown to the buyer verbatim (feature #477).
	ResultCodeUserVisible = bil24compat.ResultCodeUserVisible
	// ResultCodeTransient signals a transient/retry-able failure — DB/pool
	// errors, deadlocks, timeouts (Bil24 wire: -1, feature #477).
	ResultCodeTransient = bil24compat.ResultCodeTransient
	// ResultCodeUnknownCommand is a deprecated alias for
	// ResultCodeInvalidRequest kept for backward compatibility with the
	// #157 tests; its value moved from -1 to -2 in feature #477.
	//
	// Deprecated: use ResultCodeInvalidRequest.
	ResultCodeUnknownCommand = bil24compat.ResultCodeUnknownCommand //nolint:staticcheck // intentional re-export of deprecated alias
	// ResultCodeInvalidRequest is returned when the request is malformed
	// (missing/malformed field, unknown command name) (Bil24 wire: -2).
	ResultCodeInvalidRequest = bil24compat.ResultCodeInvalidRequest
	// ResultCodeNotFound is returned when the requested resource does not
	// exist in the platform (Bil24 wire: -3).
	ResultCodeNotFound = bil24compat.ResultCodeNotFound
	// ResultCodeUnauthorized is returned when the fid/token credential pair
	// is invalid or missing. Platform extension (feature #374).
	ResultCodeUnauthorized = bil24compat.ResultCodeUnauthorized
	// ResultCodeNotImplemented is returned for commands recognized by the
	// gateway but not yet wired to platform functionality (feature #374).
	ResultCodeNotImplemented = bil24compat.ResultCodeNotImplemented
	// ResultCodeInternalError is returned when an unexpected error prevents
	// command execution (Bil24 wire: -99). Reserved for panic-recovery.
	ResultCodeInternalError = bil24compat.ResultCodeInternalError
)

// ─── request / response envelope (aliased from the adapter package) ──────────

// bil24Request is the top-level request envelope for POST /compat/bil24/json.
// Aliased to the adapter package so the wire format has exactly one
// definition.
//
//nolint:unused // source-grep witness: alias surface kept for test #157
type bil24Request = bil24compat.Request

// bil24Response is the Bil24-compatible response envelope, aliased to the
// adapter package.
type bil24Response = bil24compat.Response

// bil24OK constructs a success response for the given command with optional
// extra payload fields. Forwarder to bil24compat.OK.
func bil24OK(command string, extra map[string]any) bil24Response {
	return bil24compat.OK(command, extra)
}

// bil24Error constructs an error response for the given command. Forwarder
// to bil24compat.Error.
func bil24Error(command string, code int, description string) bil24Response {
	return bil24compat.Error(command, code, description)
}

// writeBil24JSON writes a Bil24-envelope response with Content-Type
// application/json. Forwarder to bil24compat.WriteJSON.
func writeBil24JSON(w http.ResponseWriter, status int, resp bil24Response) {
	bil24compat.WriteJSON(w, status, resp)
}

// ─── ID translation layer (re-exported from the adapter package) ─────────────

// ErrLegacyIDNotFound is returned by TranslateLegacyID when the provided
// legacy identifier cannot be resolved to a platform UUID. Re-exported from
// the adapter package so existing references resolve to the same sentinel
// value (errors.Is still works because it is the very same variable).
var ErrLegacyIDNotFound = bil24compat.ErrLegacyIDNotFound

// TranslateLegacyID converts a legacy Bil24 identifier (actionId,
// actionEventId, orderId, ticketId, …) to the platform's UUIDv7.
// Forwarder to bil24compat.TranslateLegacyID.
func TranslateLegacyID(raw string) (uuid.UUID, error) {
	return bil24compat.TranslateLegacyID(raw)
}

// TranslatePlatformID converts a platform UUID to the Bil24 legacy ID
// format. Forwarder to bil24compat.TranslatePlatformID.
func TranslatePlatformID(id uuid.UUID) string {
	return bil24compat.TranslatePlatformID(id)
}
