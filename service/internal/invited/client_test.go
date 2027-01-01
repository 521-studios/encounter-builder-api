package invited

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type tokens struct{ now, forgot []string }

func (t *tokens) Token(context.Context) (string, error) { return t.now[0], nil }
func (t *tokens) Forget(tok string) {
	t.forgot = append(t.forgot, tok)
	if len(t.now) > 1 {
		t.now = t.now[1:]
	}
}

func TestLetIn(t *testing.T) {
	for name, c := range map[string]struct {
		answers []string // status, space, body
		calls   int
		refused Refused
		failed  bool
	}{
		"let in":               {answers: []string{`200 {"ok":true}`}, calls: 1},
		"refused":              {answers: []string{`403 {"error":"limit"}`}, calls: 1, refused: "limit"},
		"no account":           {answers: []string{`404 {"error":"no_such_account"}`}, calls: 1, refused: "no_such_account"},
		"a new token works":    {answers: []string{`401 {"error":"invalid_token"}`, `200 {"ok":true}`}, calls: 2},
		"our token's no good":  {answers: []string{`401 {}`, `401 {}`}, calls: 2, failed: true},
		"down":                 {answers: []string{`503 {"error":"unavailable"}`}, calls: 1, failed: true},
		"no such address":      {answers: []string{`404 not found`}, calls: 1, failed: true},
		"a 403 from elsewhere": {answers: []string{`403 <html>`}, calls: 1, failed: true},
		"a 403 we don't know":  {answers: []string{`403 {"error":"insufficient_scope"}`}, calls: 1, failed: true},
		"sent elsewhere":       {answers: []string{`307 `}, calls: 1, failed: true},
	} {
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			if want := []string{"Bearer a", "Bearer b"}[n]; r.Method != "POST" || r.URL.Path != "/apps/invited" || r.Header.Get("Authorization") != want || string(b) != `{"invited_by":"u7","sub":"u8"}` {
				t.Errorf("%s: call %d is %s %s, %q, %s", name, n, r.Method, r.URL.Path, r.Header.Get("Authorization"), b)
			}
			status, body, _ := strings.Cut(c.answers[n], " ")
			n++
			w.Header().Set("Location", "/apps/invited")
			w.WriteHeader(map[string]int{"200": 200, "307": 307, "401": 401, "403": 403, "404": 404, "503": 503}[status])
			_, _ = w.Write([]byte(body))
		}))
		toks := &tokens{now: []string{"a", "b"}}
		err := New(srv.URL+"/", toks).LetIn(context.Background(), "u8", "u7")
		srv.Close()
		var no Refused
		if errors.As(err, &no); no != c.refused || (err != nil) != (c.failed || c.refused != "") || n != c.calls {
			t.Errorf("%s: err %v, %d calls", name, err, n)
		}
	}
	if err := New("https://auth.test", nil).LetIn(context.Background(), "u8", "u7"); err == nil {
		t.Error("no credentials: no error")
	}
}
