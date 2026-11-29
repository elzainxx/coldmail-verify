package api

// api_live.go — the two seams of ADR-0026 on the front door: the live configuration accessor and the operator subtree's mount point. Neither changes a caller route, field or
// behaviour: with no override in force config() is exactly the Config the server was built with, and with no operator routes attached the served set is Routes() and nothing else.

import (
	"net/http"

	"github.com/coldmail-verify/control-plane/internal/config"
)

// config is the ONE way this package reads a dial. It returns the snapshot in force at the point of use (a copy: never stored, so a change is seen by the next request and no code
// path can keep a stale one). TestAPI_ReadsConfigOnlyThroughTheAccessor holds the package to it.
func (s *Server) config() config.Config {
	if s.live != nil && s.live.Overridden() {
		return s.live.Get()
	}
	return s.cfg
}

// WithLive replaces the holder of the live configuration (main.go hands the process's one holder to the server, the drainer, the orchestrator and the operator API alike, so a change
// reaches every consumer at once). A nil holder is ignored.
func (s *Server) WithLive(l *config.Live) *Server {
	if l != nil {
		s.live = l
	}
	return s
}

// Live returns the server's holder of the live configuration. It is never nil on a Server built by New.
func (s *Server) Live() *config.Live {
	if s.live == nil {
		s.live = config.NewLive(s.cfg)
	}
	return s.live
}

// OperatorRoute is one route of the operator subtree (Docs/operator-api.md): a ServeMux pattern, METHOD first, and its handler. The operator package builds them; this package only
// mounts them, beside the callers' routes but never inside Routes() (which is the callers' contract and is compared with Docs/api-contract.md).
type OperatorRoute struct {
	Pattern string
	Handler http.HandlerFunc
}

// WithOperator mounts the operator subtree. Pass nothing (or never call it) and the subtree does not exist: every /v1/admin/ path answers the ordinary not-found envelope, which is
// the fail-closed state (no operator key configured, or no database). Every pattern must be under /v1/admin/ : anything else is refused here, so the mount point cannot be used to
// add a route to the callers' surface.
func (s *Server) WithOperator(routes []OperatorRoute) *Server {
	s.operator = nil
	for _, r := range routes {
		_, path := splitPattern(r.Pattern)
		if len(path) >= len(operatorPrefix) && path[:len(operatorPrefix)] == operatorPrefix && r.Handler != nil {
			s.operator = append(s.operator, r)
		}
	}
	return s
}

// operatorPrefix is where the operator subtree lives.
const operatorPrefix = "/v1/admin/"

// servedRoutes is what Handler() serves: the callers' Routes() and, when attached, the operator subtree. Handler() is still a loop over ONE table.
func (s *Server) servedRoutes() []Route {
	rts := s.Routes()
	for _, r := range s.operator {
		rts = append(rts, Route{Pattern: r.Pattern, handler: r.Handler})
	}
	return rts
}

func splitPattern(p string) (method, path string) {
	for i := 0; i < len(p); i++ {
		if p[i] == ' ' {
			return p[:i], p[i+1:]
		}
	}
	return "", p
}
