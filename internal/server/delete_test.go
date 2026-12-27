package server

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
)

func TestDeleteFromThePage(t *testing.T) {
	e, _ := checksEnv(t)
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	do := func(c *http.Client, method, p, origin string, form url.Values) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, e.ts.URL+p, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	there := func() bool { _, err := e.srv.V.Repo("demo"); return err == nil }
	yes := url.Values{"name": {"demo"}, "confirm": {"demo"}}
	do(c, "POST", "/setup", e.ts.URL, url.Values{"password": {"long enough"}, "again": {"long enough"}})

	// Not signed in, from another site, by a device, or with the wrong name: no.
	do(&http.Client{}, "POST", "/settings/delete", e.ts.URL, yes)
	if code, _ := do(c, "POST", "/settings/delete", "http://evil.example", yes); code != 403 {
		t.Fatal(code)
	}
	e.call("DELETE", "/api/projects/demo", e.token, nil, nil, 400)
	e.call("DELETE", "/api/projects/demo?empty=1", e.token, nil, nil, 409)
	if _, b := do(c, "POST", "/settings/delete", e.ts.URL, url.Values{"name": {"demo"}, "confirm": {"dem"}}); !strings.Contains(b, "Not deleted") {
		t.Fatal(b)
	}
	if !there() {
		t.Fatal("deleted without a proper confirmation")
	}

	e.call("POST", "/api/projects/demo/checkouts", e.token, map[string]string{"folder": "/tmp/x"}, nil, 201)
	if code, b := do(c, "GET", "/settings/delete?name=demo", e.ts.URL, nil); code != 200 || !strings.Contains(b, "1 commit(s)") || !strings.Contains(b, "checked out on MacBook") {
		t.Fatal(code, b)
	}
	if code, _ := do(c, "GET", "/settings/delete?name=nope", e.ts.URL, nil); code != 404 {
		t.Fatal(code)
	}
	if _, b := do(c, "POST", "/settings/delete", e.ts.URL, yes); !strings.Contains(b, "demo is deleted") || !strings.Contains(b, "Delete for good") {
		t.Fatal(b)
	}
	if there() {
		t.Fatal("not deleted")
	}
	e.call("GET", "/api/projects/demo", e.token, nil, nil, 404)
	// A check that was under way must not bring its record back.
	e.srv.CheckProject(context.Background(), "demo")
	if !e.srv.Store.MetaOf("demo").SizeAt.IsZero() {
		t.Fatal("a check recorded a deleted project")
	}

	id := e.srv.V.Deleted()[0].ID
	if _, b := do(c, "POST", "/settings/restore", e.ts.URL, url.Values{"id": {id}}); !strings.Contains(b, "Restored.") || !there() {
		t.Fatal(b)
	}
	do(c, "POST", "/settings/delete", e.ts.URL, yes)
	id = e.srv.V.Deleted()[0].ID
	if _, b := do(c, "POST", "/settings/purge", e.ts.URL, url.Values{"id": {id}}); !strings.Contains(b, "deleted for good") || len(e.srv.V.Deleted()) != 0 {
		t.Fatal(b)
	}
}
