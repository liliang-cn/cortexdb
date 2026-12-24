package httpapi

import (
	"net/http"

	"github.com/liliang-cn/cortexdb/v2/pkg/authz"
)

// GuardOperator puts next behind the policy opts describes, for the endpoints
// that are about the server rather than about rows in it: metrics and runtime
// variables. With no token and no keys it is next unchanged, as the API itself
// is. Otherwise it takes a key of that policy that is confined to nothing:
// these figures cover the whole store, so a key held to part of it has no
// view of them.
func GuardOperator(opts Options, next http.Handler) (http.Handler, error) {
	src := authz.StaticKeySource(opts.Keys)
	if opts.Keys == nil {
		var err error
		src, err = authz.ResolveSource(opts.KeyFile, opts.Token)
		if err != nil {
			return nil, err
		}
	}
	return authenticateFrom(src, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key, ok := r.Context().Value(keyContext{}).(authz.Key); ok && !key.Scope.IsZero() {
			writeError(w, http.StatusForbidden, "this key is confined; server metrics cover the whole store")
			return
		}
		next.ServeHTTP(w, r)
	})), nil
}
