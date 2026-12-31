package tlsauth

import (
	"log/slog"
	"net/http"

	"github.com/voxpupuli/vx-muro/internal/config"
	"github.com/voxpupuli/vx-muro/internal/httperr"
	"github.com/voxpupuli/vx-muro/internal/metrics"
	"github.com/voxpupuli/vx-muro/internal/wire"
)

// rolePrefix is the path prefix each role may use; it names the refused
// prefix in a 403.
var rolePrefix = map[config.Role]string{
	config.RoleCompiler: "/pdb",
	config.RoleReader:   "/v1",
}

// RoleOf returns the role and certname of the request's client certificate.
// ok is false when there is no client certificate or its certname is not in
// idmap; certname is still returned in the latter case.
func RoleOf(r *http.Request, idmap map[string]config.Role) (role config.Role, certname string, ok bool) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return "", "", false
	}
	certname = r.TLS.PeerCertificates[0].Subject.CommonName
	role, ok = idmap[certname]
	return role, certname, ok
}

// RequireRole passes requests whose client certificate has role to next and
// answers every other request 403 with a one-line JSON error, logged at WARN
// and counted in m by role.
func RequireRole(role config.Role, idmap map[string]config.Role, m *metrics.Metrics, log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, certname, ok := RoleOf(r, idmap)
		if ok && got == role {
			next.ServeHTTP(w, r)
			return
		}
		m.RoleRefusals.WithLabelValues(string(role)).Inc()
		log.Warn("request refused: the certificate's role may not use this path", "certname", wire.Clip(certname),
			"required_role", string(role), "remote", r.RemoteAddr)
		msg := "a client certificate is required to use " + rolePrefix[role]
		if certname != "" {
			msg = "certificate " + certname + " is not allowed to use " + rolePrefix[role]
		}
		httperr.Write(w, http.StatusForbidden, msg)
	})
}
