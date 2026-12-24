package rpcserver

import (
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/liliang-cn/cortexdb/v2/internal/errkind"
)

// toStatus maps facade errors onto canonical gRPC codes. What an error means
// is errkind's to say, for this server and pkg/httpapi alike.
func toStatus(err error) error {
	if err == nil {
		return nil
	}
	return status.Error(codeFor(errkind.Of(err)), err.Error())
}

func codeFor(kind errkind.Kind) codes.Code {
	switch kind {
	case errkind.Canceled:
		return codes.Canceled
	case errkind.Deadline:
		return codes.DeadlineExceeded
	case errkind.Invalid:
		return codes.InvalidArgument
	case errkind.NotFound:
		return codes.NotFound
	case errkind.ConditionFailed, errkind.Unavailable:
		return codes.FailedPrecondition
	default:
		return codes.Internal
	}
}
