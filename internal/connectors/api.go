package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Routes registers the connector API on mux (web.Server.Routes):
//
//	GET    /api/connectors                 -> {"connectors":[Status...]}
//	POST   /api/connectors/{name}          body {"<config key>":"<value>"...} -> Status
//	POST   /api/connectors/{name}/test     -> Status
//	PUT    /api/connectors/{name}/secret   body {"value":"..."} -> SecretChange (write-only)
//	DELETE /api/connectors/{name}/secret   -> SecretChange
//	POST   /api/connectors/telegram/word   -> {"word","expires"} (one-time, 15 min)
//	POST   /api/connectors/telegram/chats  -> {"chats":[Chat...]} that sent the word
//	POST   /api/connectors/forgejo/ssh-key -> SSHKey
//	POST   /api/connectors/forgejo/host-key/scan body {"host","fingerprint"} -> {"host","keys":[HostKey...]}
//	POST   /api/connectors/forgejo/host-key/pin  body {"host","port","fingerprint"} -> Status
//
// A config body with a key named like token|secret|key|password is a 400:
// secrets go only through the write-only secret route, whose value is
// never returned, logged or put in an event. Every write needs the owner's
// browser identity (Identity) in a passkey session (Passkey) and records an
// audit event; the read-only helpers (test, chats) need the identity. The
// host-key scan needs a passkey too and only scans the configured host.
func (r *Registry) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/connectors", r.apiList)
	mux.HandleFunc("POST /api/connectors/{name}", r.apiConfigure)
	mux.HandleFunc("POST /api/connectors/{name}/test", r.apiTest)
	mux.HandleFunc("PUT /api/connectors/{name}/secret", r.apiSetSecret)
	mux.HandleFunc("DELETE /api/connectors/{name}/secret", r.apiRemoveSecret)
	mux.HandleFunc("POST /api/connectors/telegram/word", r.apiTelegramWord)
	mux.HandleFunc("POST /api/connectors/telegram/chats", r.apiTelegramChats)
	mux.HandleFunc("POST /api/connectors/forgejo/ssh-key", r.apiSSHKey)
	mux.HandleFunc("POST /api/connectors/forgejo/host-key/scan", r.apiScanHostKeys)
	mux.HandleFunc("POST /api/connectors/forgejo/host-key/pin", r.apiPinHostKey)
}

var errNotOwner = errors.New("only the owner's browser session may change connectors")

// who returns the identity behind a write; false refuses it (403).
func (r *Registry) who(w http.ResponseWriter, req *http.Request) (string, bool) {
	if r.Identity != nil {
		if who, ok := r.Identity(req); ok {
			return who, true
		}
	}
	writeErr(w, http.StatusForbidden, errNotOwner)
	return "", false
}

var errNeedPasskey = errors.New("changing connectors needs a session signed in with a passkey: sign out and sign in again with your passkey")

// writer is who for writes that change what Baton trusts or where it sends
// things (settings, secrets, SSH key, host key): a passkey session only.
func (r *Registry) writer(w http.ResponseWriter, req *http.Request) (string, bool) {
	who, ok := r.who(w, req)
	if !ok {
		return "", false
	}
	if r.Passkey == nil || !r.Passkey(req) {
		writeErr(w, http.StatusForbidden, errNeedPasskey)
		return "", false
	}
	return who, true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

func errCode(err error) int {
	switch {
	case errors.Is(err, ErrUnknown):
		return http.StatusNotFound
	case errors.Is(err, ErrBadConfig):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

func (r *Registry) apiList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"connectors": r.List()})
}

func (r *Registry) apiConfigure(w http.ResponseWriter, req *http.Request) {
	name := req.PathValue("name")
	if _, ok := resolve(name); !ok {
		writeErr(w, http.StatusNotFound, ErrUnknown)
		return
	}
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16<<10)).Decode(&raw); err != nil || raw == nil {
		writeErr(w, http.StatusBadRequest, errors.New("body must be a JSON object of config settings"))
		return
	}
	// Secret-like keys first: the error names the key, never its value.
	for k := range raw {
		if SecretLikeKey(k) {
			writeErr(w, http.StatusBadRequest, errors.New("key "+quote(k)+" looks like a secret; paste secrets in the write-only secret field (or `baton connector set`)"))
			return
		}
	}
	who, ok := r.writer(w, req)
	if !ok {
		return
	}
	cfg := make(map[string]string, len(raw))
	for k, v := range raw {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			writeErr(w, http.StatusBadRequest, errors.New("setting "+quote(k)+" must be a string"))
			return
		}
		cfg[k] = s
	}
	if err := r.ConfigureAs(name, cfg, who); err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	s, err := r.Get(name)
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	writeJSON(w, http.StatusOK, s)
}

func (r *Registry) apiTest(w http.ResponseWriter, req *http.Request) {
	name := req.PathValue("name")
	if _, ok := resolve(name); !ok {
		writeErr(w, http.StatusNotFound, ErrUnknown)
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 4*time.Minute)
	defer cancel()
	writeJSON(w, http.StatusOK, r.Test(ctx, name))
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func (r *Registry) apiSetSecret(w http.ResponseWriter, req *http.Request) {
	name := req.PathValue("name")
	if _, ok := resolve(name); !ok {
		writeErr(w, http.StatusNotFound, ErrUnknown)
		return
	}
	who, ok := r.writer(w, req)
	if !ok {
		return
	}
	var body struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 16<<10)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"value":"<secret>"}`))
		return
	}
	// Pasted values often carry a trailing newline or spaces around them.
	ch, err := r.SetSecret(name, strings.TrimSpace(body.Value), who)
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

func (r *Registry) apiRemoveSecret(w http.ResponseWriter, req *http.Request) {
	name := req.PathValue("name")
	if _, ok := resolve(name); !ok {
		writeErr(w, http.StatusNotFound, ErrUnknown)
		return
	}
	who, ok := r.writer(w, req)
	if !ok {
		return
	}
	ch, err := r.RemoveSecret(name, who)
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	writeJSON(w, http.StatusOK, ch)
}

func (r *Registry) apiTelegramWord(w http.ResponseWriter, req *http.Request) {
	if _, ok := r.who(w, req); !ok {
		return
	}
	word, exp, err := r.TelegramWord()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"word": word, "expires": exp.UTC().Format(time.RFC3339)})
}

func (r *Registry) apiTelegramChats(w http.ResponseWriter, req *http.Request) {
	if _, ok := r.who(w, req); !ok {
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 20*time.Second)
	defer cancel()
	chats, err := r.TelegramChats(ctx)
	if err != nil {
		code := errCode(err)
		if code == http.StatusInternalServerError {
			code = http.StatusBadGateway
		}
		writeErr(w, code, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"chats": chats})
}

func (r *Registry) apiSSHKey(w http.ResponseWriter, req *http.Request) {
	who, ok := r.writer(w, req)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
	defer cancel()
	k, err := r.ForgejoSSHKey(ctx, who)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, k)
}

type hostKeyReq struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Fingerprint string `json:"fingerprint"`
}

func (r *Registry) hostKeyReq(w http.ResponseWriter, req *http.Request) (hostKeyReq, bool) {
	var b hostKeyReq
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&b); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"host","fingerprint"[,"port"]}`))
		return b, false
	}
	// Only the configured Forgejo host is ever scanned or pinned: the
	// request cannot point ssh-keyscan anywhere else.
	host := r.ForgejoHost()
	if host == "" {
		writeErr(w, http.StatusBadRequest, errors.New("no Forgejo host: set the forgejo url (or ssh_url) first"))
		return b, false
	}
	if given := strings.TrimSpace(b.Host); given != "" && !strings.EqualFold(given, host) {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("only the configured Forgejo host %s is scanned", host))
		return b, false
	}
	b.Host = host
	return b, true
}

func (r *Registry) apiScanHostKeys(w http.ResponseWriter, req *http.Request) {
	if _, ok := r.writer(w, req); !ok {
		return
	}
	b, ok := r.hostKeyReq(w, req)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
	defer cancel()
	keys, err := r.ScanHostKeys(ctx, b.Host, b.Fingerprint)
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"host": b.Host, "keys": keys})
}

func (r *Registry) apiPinHostKey(w http.ResponseWriter, req *http.Request) {
	who, ok := r.writer(w, req)
	if !ok {
		return
	}
	b, ok := r.hostKeyReq(w, req)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
	defer cancel()
	s, err := r.PinHostKey(ctx, b.Host, b.Port, b.Fingerprint, who)
	if err != nil {
		writeErr(w, errCode(err), err)
		return
	}
	writeJSON(w, http.StatusOK, s)
}
