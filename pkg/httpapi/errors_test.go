package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
)

func TestStatusFor(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, http.StatusOK},
		{errors.New("boom"), http.StatusInternalServerError},
		{errors.New("memory abc not found"), http.StatusNotFound},
		{cortexdb.ErrPreconditionFailed, http.StatusPreconditionFailed},
		// gRPC called this the caller's to act on while REST answered 500.
		{fmt.Errorf("recall_log_list: %w", cortexdb.ErrRecallLogOff), http.StatusConflict},
	} {
		if got := statusFor(tc.err); got != tc.want {
			t.Errorf("statusFor(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
}
