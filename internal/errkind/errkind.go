// Package errkind says what kind of failure a facade error is, so the gRPC and
// REST servers give one error the same meaning: it must not be the caller's
// fault on one port and the server's on the other.
package errkind

import (
	"context"
	"errors"
	"strings"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
	"github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

// Kind is what a failure means to the caller.
type Kind int

const (
	// Internal is a failure of the server, and what an unknown error is.
	Internal Kind = iota
	// Canceled is a request whose caller went away.
	Canceled
	// Deadline is a request that ran out of time.
	Deadline
	// Invalid is a request that can never succeed as written.
	Invalid
	// NotFound names something that is not there.
	NotFound
	// ConditionFailed is a conditional write whose condition did not hold.
	ConditionFailed
	// Unavailable is a valid request this brain is not set up to answer: no
	// embedder, no recall log, a backend without the feature.
	Unavailable
)

var sentinels = []struct {
	kind Kind
	errs []error
}{
	{Canceled, []error{context.Canceled}},
	{Deadline, []error{context.DeadlineExceeded, core.ErrGuardedReadTimeout}},
	{ConditionFailed, []error{cortexdb.ErrPreconditionFailed}},
	{Unavailable, []error{
		cortexdb.ErrRecallLogOff, cortexdb.ErrImportedTablesUnsupported, cortexdb.ErrBackupUnsupported,
		cortexdb.ErrEmbedderNotConfigured, cortexdb.ErrNoMediaDeriver, cortexdb.ErrNoMediaEmbedder,
		graph.ErrPropertyGraphReadOnly, graph.ErrChangesPruned,
	}},
	{NotFound, []error{core.ErrNotFound}},
	{Invalid, []error{
		cortexdb.ErrInvalidOntology, cortexdb.ErrConflictingConditions, cortexdb.ErrNoPropertyKey,
		cortexdb.ErrUnsupportedMedia, cortexdb.ErrMediaTooLarge, cortexdb.ErrMediaHashMismatch,
		cortexdb.ErrNonPositiveRadius, cortexdb.ErrNoMentions, cortexdb.ErrEmptyText, cortexdb.ErrInvalidVector,
		core.ErrInvalidDimension, core.ErrInvalidVector, core.ErrEmptyQuery, core.ErrGuardedReadRefused,
		graph.ErrRemoteJSONLDContext,
	}},
}

// phrases classify the errors the facade returns as plain text. They are read
// only when no sentinel matched, so an error that has one is never decided by
// what its message happens to say.
var phrases = []struct {
	kind Kind
	text string
}{
	{NotFound, "not found"},
	{Invalid, "is required"},
	{Invalid, "empty text"},
	{Invalid, "invalid"},
	// A tool decodes its own arguments, so a wrongly typed field arrives as an
	// unmarshal error.
	{Invalid, "cannot unmarshal"},
}

// Of is the kind of err, which must not be nil.
func Of(err error) Kind {
	for _, s := range sentinels {
		for _, target := range s.errs {
			if errors.Is(err, target) {
				return s.kind
			}
		}
	}
	lower := strings.ToLower(err.Error())
	for _, p := range phrases {
		if strings.Contains(lower, p.text) {
			return p.kind
		}
	}
	return Internal
}
