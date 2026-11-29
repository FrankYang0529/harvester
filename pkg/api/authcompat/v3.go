package authcompat

import (
	"net/http"
	"time"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
	"github.com/rancher/wrangler/v3/pkg/schemas/validation"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/harvester/harvester/pkg/auth"
)

const (
	// rancherVersion is the Rancher release whose API this package reproduces. The UI reads it
	// to decide which features to offer.
	rancherVersion = "v2.15.3"

	// pingInterval keeps /v3/subscribe alive: the UI closes a socket that is silent for 35
	// seconds. Rancher's norman pings every 5 seconds.
	pingInterval = 5 * time.Second
)

func (h *Handler) rancherVersion(rw http.ResponseWriter, _ *http.Request) {
	writeJSON(rw, http.StatusOK, map[string]any{"Version": rancherVersion, "GitCommit": "", "RancherPrime": "false"})
}

// schemas lists the one norman type the UI uses, token. The UI needs the list to load and
// shows the Account & API Keys page only when a token schema exists.
func (h *Handler) schemas(rw http.ResponseWriter, _ *http.Request) {
	writeJSON(rw, http.StatusOK, map[string]any{
		"type":         "collection",
		"resourceType": "schema",
		"data": []map[string]any{{
			"id":                "token",
			"type":              "schema",
			"pluralName":        "tokens",
			"collectionMethods": []string{http.MethodGet, http.MethodPost},
			"resourceMethods":   []string{http.MethodGet, http.MethodDelete},
			"links":             map[string]any{"self": "/v3/schemas/token", "collection": "/v3/tokens"},
		}},
	})
}

var upgrader = websocket.Upgrader{}

// subscribe accepts the UI's norman event socket. Nothing it watches changes through
// Harvester, so it only pings and drops what the client sends.
func (h *Handler) subscribe(rw http.ResponseWriter, req *http.Request) {
	conn, err := upgrader.Upgrade(rw, req, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for {
			if _, _, err := conn.NextReader(); err != nil {
				return
			}
		}
	}()
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		if err := conn.WriteJSON(map[string]any{"name": "ping", "data": map[string]any{}}); err != nil {
			return
		}
		select {
		case <-closed:
			return
		case <-req.Context().Done():
			return
		case <-ticker.C:
		}
	}
}

func tokenObject(t *auth.Token, current *auth.Token, now time.Time) map[string]any {
	var ttl int64
	if !t.ExpiresAt.IsZero() && !t.Created.IsZero() {
		ttl = t.ExpiresAt.Sub(t.Created).Milliseconds()
	}
	link := "/v3/tokens/" + t.Name
	return map[string]any{
		"id":            t.Name,
		"type":          "token",
		"baseType":      "token",
		"name":          t.Name,
		"description":   t.Description,
		"userId":        auth.AdminUserID,
		"userPrincipal": adminPrincipalID,
		"authProvider":  "local",
		"isDerived":     t.Kind == auth.KindAPIKey,
		"current":       current != nil && current.Name == t.Name,
		"expired":       t.Expired(now),
		"expiresAt":     formatTime(t.ExpiresAt),
		"ttl":           ttl,
		"created":       formatTime(t.Created),
		"lastUsedAt":    nil,
		"clusterId":     "",
		"enabled":       true,
		"labels":        map[string]any{},
		"links":         map[string]any{"self": link, "remove": link},
	}
}

// tokens lists the sessions and API keys for the Account page.
func (h *Handler) tokens(rw http.ResponseWriter, req *http.Request) {
	tokens, err := h.auth.Tokens()
	if err != nil {
		writeServerError(rw, err)
		return
	}
	current, _ := auth.TokenFrom(req.Context())
	now := time.Now()
	data := make([]map[string]any, 0, len(tokens))
	for _, t := range tokens {
		data = append(data, tokenObject(t, current, now))
	}
	writeJSON(rw, http.StatusOK, map[string]any{"type": "collection", "resourceType": "token", "data": data})
}

type createTokenRequest struct {
	Description string `json:"description"`
	// TTL is in milliseconds. Zero means the key never expires.
	TTL int64 `json:"ttl"`
}

// createToken creates an API key. The response is the only time the key is shown.
func (h *Handler) createToken(rw http.ResponseWriter, req *http.Request) {
	var in createTokenRequest
	if !decode(rw, req, &in) {
		return
	}
	if in.TTL < 0 {
		auth.WriteError(rw, badRequest, "ttl must not be negative")
		return
	}
	bearer, token, err := h.auth.IssueToken(auth.KindAPIKey, in.Description, time.Duration(in.TTL)*time.Millisecond)
	if err != nil {
		writeServerError(rw, err)
		return
	}
	current, _ := auth.TokenFrom(req.Context())
	out := tokenObject(token, current, time.Now())
	out["ttl"] = in.TTL
	out["token"] = bearer
	writeJSON(rw, http.StatusCreated, out)
}

func (h *Handler) token(rw http.ResponseWriter, req *http.Request) {
	token, err := h.auth.Token(mux.Vars(req)["id"])
	if writeTokenError(rw, err) {
		return
	}
	current, _ := auth.TokenFrom(req.Context())
	writeJSON(rw, http.StatusOK, tokenObject(token, current, time.Now()))
}

func (h *Handler) deleteToken(rw http.ResponseWriter, req *http.Request) {
	if writeTokenError(rw, h.auth.Revoke(mux.Vars(req)["id"])) {
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

func writeTokenError(rw http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return false
	case apierrors.IsNotFound(err):
		auth.WriteError(rw, validation.NotFound, "token not found")
	default:
		writeServerError(rw, err)
	}
	return true
}
