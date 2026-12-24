package httpapi

import (
	"net/http"

	"github.com/liliang-cn/cortexdb/v2/internal/errkind"
)

// statusFor maps a facade error onto an HTTP status: rpcserver.toStatus with a
// different vocabulary. What an error means is errkind's to say for both.
func statusFor(err error) int {
	if err == nil {
		return http.StatusOK
	}
	switch errkind.Of(err) {
	case errkind.Canceled:
		// 499: the request died with the caller. Reporting it as a 500 would
		// record a fault the server did not have, in a response nobody reads.
		return statusClientClosedRequest
	case errkind.Deadline:
		return http.StatusGatewayTimeout
	case errkind.Invalid:
		return http.StatusBadRequest
	case errkind.NotFound:
		return http.StatusNotFound
	case errkind.ConditionFailed:
		return http.StatusPreconditionFailed
	case errkind.Unavailable:
		// Not 503: that asks the caller to retry, and only a change to how
		// the brain is set up will help.
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

// statusClientClosedRequest is nginx's 499. Go has no constant for it because
// it is not in the RFC, but it is the code every log reader already knows.
const statusClientClosedRequest = 499
