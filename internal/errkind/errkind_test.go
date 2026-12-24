package errkind

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

func TestOf(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want Kind
	}{
		{errors.New("boom"), Internal},
		{errors.New("memory abc not found"), NotFound},
		{errors.New("knowledge_id is required"), Invalid},
		{errors.New("json: cannot unmarshal number into Go struct field"), Invalid},
		{fmt.Errorf("recall: %w", context.Canceled), Canceled},
		{fmt.Errorf("save: %w", cortexdb.ErrPreconditionFailed), ConditionFailed},
		{fmt.Errorf("recall_log_list: %w", cortexdb.ErrRecallLogOff), Unavailable},
		{cortexdb.ErrEmbedderNotConfigured, Unavailable},
		{graph.ErrChangesPruned, Unavailable},
		// The sentinel decides, whatever the text around it says.
		{fmt.Errorf("invalid moment: %w", cortexdb.ErrBackupUnsupported), Unavailable},
		{fmt.Errorf("index not found: %w", context.DeadlineExceeded), Deadline},
	} {
		if got := Of(tc.err); got != tc.want {
			t.Errorf("Of(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
