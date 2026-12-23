package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeInfrared answers the calls an install sends, as the API does, and
// records them.
type fakeInfrared struct {
	mu       sync.Mutex
	calls    []string
	bodies   map[string][]byte
	products map[string]bool
	repos    []repo
	network  bool
	public   *bool
	role     string
	env      map[string]zoneEnv
}

func newFake() *fakeInfrared {
	return &fakeInfrared{bodies: map[string][]byte{}, products: map[string]bool{}, role: "org-admin", env: map[string]zoneEnv{},
		repos: []repo{{Owner: "acme-gh", Name: "other"}}}
}

func (f *fakeInfrared) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer person-token" {
		w.WriteHeader(401)
		return
	}
	body, _ := io.ReadAll(r.Body)
	key := r.Method + " " + r.URL.Path
	if r.URL.RawQuery != "" {
		key += "?" + r.URL.RawQuery
	}
	f.calls = append(f.calls, key)
	f.bodies[key] = body
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
	j := func(v any) { json.NewEncoder(w).Encode(v) }
	switch {
	case key == "GET /api/v1/auth/me":
		j(map[string]any{"user": "google-1", "displayName": "A Person", "roles": []map[string]string{{"org": "acme", "role": f.role}, {"org": "other", "role": "viewer"}}})
	case key == "GET /api/v1/orgs/acme":
		o := map[string]any{"name": "acme", "spec": map[string]any{}}
		if f.public != nil {
			o["spec"] = map[string]any{"limits": map[string]any{"publicEnvironments": *f.public}}
		}
		j(o)
	case key == "GET /api/v1/orgs/acme/repos":
		j(map[string]any{"repos": f.repos})
	case key == "POST /api/v1/orgs/acme/repos":
		var nr newRepo
		json.Unmarshal(body, &nr)
		f.repos = append(f.repos, repo{Owner: "acme-gh", Name: nr.Name})
		w.WriteHeader(201)
		j(repo{Owner: "acme-gh", Name: nr.Name})
	case r.Method == "POST" && len(parts) == 5 && parts[4] == "starter":
		zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if err != nil {
			w.WriteHeader(422)
			return
		}
		j(map[string]any{"commit": "abcdef0123456", "files": len(zr.File), "kind": "go"})
	case key == "GET /api/v1/orgs/acme/network-service":
		j(map[string]any{"enabled": f.network, "available": true, "phase": map[bool]string{true: "Ready", false: "Off"}[f.network],
			"notice": "The network service is $25 a month for your org.",
			"ports": func() []map[string]any {
				if !f.network || !f.products["my-world"] {
					return nil
				}
				return []map[string]any{{"zone": "my-world-production", "name": "minecraft", "protocol": "TCP", "state": "Serving", "hostname": "net.acme.example.cloud", "reachablePort": 25565}}
			}()})
	case key == "PUT /api/v1/orgs/acme/network-service":
		f.network = true
		j(map[string]any{"enabled": true})
	case r.Method == "GET" && len(parts) == 4 && parts[2] == "products":
		if !f.products[parts[3]] {
			w.WriteHeader(404)
			j(map[string]string{"title": "Not Found"})
			return
		}
		j(map[string]any{"name": parts[3], "generation": 3})
	case key == "POST /api/v1/orgs/acme/products":
		var req struct{ Name string }
		json.Unmarshal(body, &req)
		f.products[req.Name] = true
		w.WriteHeader(201)
		j(map[string]any{"name": req.Name, "generation": 1})
	case len(parts) == 7 && parts[6] == "env" && r.Method == "GET":
		e := f.env[parts[5]]
		e.Generation = 2
		j(e)
	case len(parts) == 7 && parts[6] == "env" && r.Method == "PUT":
		var req struct {
			Env     []envVar    `json:"env"`
			Secrets []secretSet `json:"secrets"`
		}
		json.Unmarshal(body, &req)
		e := zoneEnv{Env: req.Env}
		for _, s := range req.Secrets {
			e.Secrets = append(e.Secrets, struct {
				Name string `json:"name"`
			}{s.Name})
		}
		f.env[parts[5]] = e
		j(e)
	case len(parts) == 5 && parts[4] == "status":
		j(map[string]any{"state": "healthy", "zones": []map[string]any{{"name": parts[3] + "-production", "version": "v0.1.1", "state": "healthy"}}})
	case len(parts) == 5 && parts[4] == "links":
		j([]map[string]any{{"kind": "zone", "url": "https://" + parts[3] + ".acme.example.cloud/", "zone": parts[3] + "-production"}})
	default:
		w.WriteHeader(404)
	}
}

func (f *fakeInfrared) saw(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// fakeGitHub serves template repos as codeload does: a zip with one top folder.
func fakeGitHub(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /<owner>/<repo>/zip/<ref>
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if len(parts) != 4 {
			w.WriteHeader(404)
			return
		}
		var b bytes.Buffer
		zw := zip.NewWriter(&b)
		top := parts[1] + "-" + parts[3] + "/"
		for name, body := range map[string]string{"main.go": "package main", "go.mod": "module x", "README.md": "#", "server/main.go": "package main // site", "server/go.mod": "module showcase-server", "server/main_test.go": "package main", "showcase/words.py": "#"} {
			w, _ := zw.Create(top + name)
			w.Write([]byte(body))
		}
		zw.Close()
		w.Write(b.Bytes())
	}))
}

type testHub struct {
	hub   *hub
	srv   *httptest.Server
	api   *fakeInfrared
	gh    *httptest.Server
	dir   string
	jar   []*http.Cookie
	t     *testing.T
	store *store
}

func newTestHub(t *testing.T) *testHub {
	f := newFake()
	apiSrv := httptest.NewServer(http.StripPrefix("", f))
	t.Cleanup(apiSrv.Close)
	gh := fakeGitHub(t)
	t.Cleanup(gh.Close)
	old := codeload
	codeload = gh.URL
	t.Cleanup(func() { codeload = old })
	dir := t.TempDir()
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	seal, _ := newSealer(strings.Repeat("k", 40))
	h := &hub{in: &installer{apiBase: apiSrv.URL + "/api", hubURL: "https://hub.example.org", hc: http.DefaultClient, store: st, billing: freeBilling{}, now: time.Now},
		seal: seal, public: "https://hub.example.org", infraredUI: apiSrv.URL}
	return &testHub{hub: h, api: f, gh: gh, dir: dir, t: t, store: st}
}

func (th *testHub) do(method, path string, form url.Values, sameSite bool) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, "https://hub.example.org"+path, body)
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if sameSite {
		r.Header.Set("Origin", "https://hub.example.org")
	} else if method == "POST" {
		r.Header.Set("Origin", "https://evil.example.com")
	}
	for _, c := range th.jar {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	th.hub.routes().ServeHTTP(w, r)
	for _, c := range w.Result().Cookies() {
		th.jar = []*http.Cookie{c}
	}
	return w
}

func (th *testHub) signIn() {
	w := th.do("POST", "/signin", url.Values{"token": {"person-token"}}, true)
	if w.Code != http.StatusSeeOther {
		th.t.Fatalf("sign in: %d %s", w.Code, w.Body)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	for range 200 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func installForm(extra ...string) url.Values {
	v := url.Values{"name": {"my-world"}, "title": {"Crème Island"}, "operators": {"Steve_1"}, "public": {"on"}, "eula": {"on"}}
	for i := 0; i+1 < len(extra); i += 2 {
		v.Set(extra[i], extra[i+1])
	}
	return v
}

func TestTheStackRenders(t *testing.T) {
	st, err := loadStack("world")
	if err != nil {
		t.Fatal(err)
	}
	vals, err := st.values(map[string]string{"name": "my-world", "title": `Say "hi": {{.Org}}`, "operators": "Steve_1, .Alex", "network": "on", "bedrock": "on"})
	if err != nil {
		t.Fatal(err)
	}
	vals["Org"], vals["HubURL"] = "acme", "https://hub.example.org"
	r, err := st.render(vals)
	if err != nil {
		t.Fatal(err)
	}
	pc, _ := r.piece("server")
	if pc.Product.Name != "my-world" || pc.Repo.Name != "my-world" || !pc.Repo.Private || strings.Join(pc.zones(), ",") != "my-world-production" {
		t.Fatalf("server piece: %+v", pc)
	}
	env := map[string]string{}
	for _, e := range pc.zoneEnvFromSpec("my-world-production") {
		env[e.Name] = e.Value
	}
	if env["WORLD_NAME"] != `Say "hi": {{.Org}}` || env["BEDROCK"] != "true" || env["PROXY_PROTOCOL"] != "true" || env["EULA"] != "true" ||
		env["SHOWCASE_SETUP_URL"] != "https://hub.example.org/orgs/acme/worlds/my-world#site" || env["OP_PLAYERS"] != "Steve_1, .Alex" {
		t.Errorf("env: %v", env)
	}
	if !hasPorts(pc) || !isPublic(pc) {
		t.Error("with the network service the zone claims its ports, and it is public by default")
	}
	// Without the network service: no ports, and Bedrock off whatever was asked.
	vals["Network"] = false
	r, _ = st.render(vals)
	pc, _ = r.piece("server")
	if hasPorts(pc) {
		t.Error("no network service, no ports")
	}
	for _, e := range pc.zoneEnvFromSpec("my-world-production") {
		if e.Name == "BEDROCK" && e.Value != "false" {
			t.Error("Bedrock needs the network service")
		}
	}
	site, ok := r.piece("site")
	if !ok || !site.OnDemand || site.Product.Name != "my-world-site" || !isPublic(site) {
		t.Errorf("site piece: %+v", site)
	}
}

func TestInputsAreChecked(t *testing.T) {
	st, _ := loadStack("world")
	for _, bad := range []map[string]string{
		{"name": "My World", "title": "x", "operators": "Steve"},
		{"name": "kube-", "title": "x", "operators": "Steve"},
		{"name": "my-world", "title": "line\nbreak", "operators": "Steve"},
		{"name": "my-world", "title": "x", "operators": "Steve; rm"},
		{"name": "my-world", "title": "", "operators": "Steve"},
	} {
		if _, err := st.values(bad); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
}

func TestSessionIsSealedAndExpires(t *testing.T) {
	s, _ := newSealer(strings.Repeat("k", 40))
	c, _ := s.seal(session{Token: "person-token", Expires: time.Now().Add(time.Hour)})
	if strings.Contains(c, "person-token") {
		t.Fatal("the cookie shows the token")
	}
	if v, ok := s.open(c); !ok || v.Token != "person-token" {
		t.Fatal("a sealed session should open")
	}
	other, _ := newSealer(strings.Repeat("z", 40))
	if _, ok := other.open(c); ok {
		t.Error("another key opened it")
	}
	old, _ := s.seal(session{Token: "t", Expires: time.Now().Add(-time.Minute)})
	if _, ok := s.open(old); ok {
		t.Error("an expired session opened")
	}
	if _, err := newSealer("short"); err == nil {
		t.Error("a short key was accepted")
	}
}

func TestSignInNeedsAnOrgAdminToken(t *testing.T) {
	th := newTestHub(t)
	if w := th.do("POST", "/signin", url.Values{"token": {"wrong"}}, true); w.Code != http.StatusUnauthorized {
		t.Errorf("a token Infrared refuses: %d", w.Code)
	}
	th.api.role = "viewer"
	if w := th.do("POST", "/signin", url.Values{"token": {"person-token"}}, true); w.Code != http.StatusForbidden {
		t.Errorf("a token that is org admin nowhere: %d", w.Code)
	}
	th.api.role = "org-admin"
	if w := th.do("POST", "/signin", url.Values{"token": {"person-token"}}, false); w.Code != http.StatusForbidden {
		t.Errorf("a sign-in posted from another site: %d", w.Code)
	}
	th.signIn()
	w := th.do("GET", "/", nil, true)
	if !strings.Contains(w.Body.String(), `href="/orgs/acme"`) || strings.Contains(w.Body.String(), `href="/orgs/other"`) {
		t.Errorf("home should list the orgs the person is org admin of, alone:\n%s", w.Body)
	}
	if w := th.do("GET", "/orgs/other", nil, true); w.Code != http.StatusForbidden {
		t.Errorf("an org the person only views: %d", w.Code)
	}
}

func TestInstallAWorld(t *testing.T) {
	th := newTestHub(t)
	th.signIn()
	page := th.do("GET", "/orgs/acme", nil, true).Body.String()
	if !strings.Contains(page, "Install a world") || !strings.Contains(page, "$25 a month") {
		t.Fatalf("the org page should offer an install and say what the network service costs:\n%s", page)
	}
	// The network service costs the org: without the person's agreement, nothing is made.
	if w := th.do("POST", "/orgs/acme/worlds", installForm("network", "on"), true); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("network without agreeing to its cost: %d", w.Code)
	}
	if got := th.api.saw("POST"); len(got) != 0 {
		t.Fatalf("a refused install made %v", got)
	}
	if w := th.do("POST", "/orgs/acme/worlds", installForm("network", "on", "pay", "on"), false); w.Code != http.StatusForbidden {
		t.Fatalf("an install posted from another site: %d", w.Code)
	}
	w := th.do("POST", "/orgs/acme/worlds", installForm("network", "on", "pay", "on"), true)
	if w.Code != http.StatusAccepted {
		t.Fatalf("install: %d %s", w.Code, w.Body)
	}
	if w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), "ADMIN_TOKEN") {
		t.Fatal("the admin token is shown once, never cached")
	}
	waitFor(t, "the install", func() bool {
		r := th.store.view("acme")
		return r != nil && r.find("my-world", "server").State != "installing"
	})
	rec := th.store.view("acme")
	p := rec.find("my-world", "server")
	if p.State != "installed" || p.Repo != "acme-gh/my-world" {
		t.Fatalf("record: %+v", p)
	}
	if rec.Plan != "free" {
		t.Errorf("an org's record names its plan: %q", rec.Plan)
	}
	writes := th.api.saw("P")
	want := []string{"POST /api/v1/orgs/acme/repos", "POST /api/v1/orgs/acme/repos/my-world/starter", "PUT /api/v1/orgs/acme/network-service", "POST /api/v1/orgs/acme/products", "PUT /api/v1/orgs/acme/products/my-world/zones/my-world-production/env"}
	if strings.Join(writes, "\n") != strings.Join(want, "\n") {
		t.Fatalf("writes:\n%s", strings.Join(writes, "\n"))
	}
	// The secret went to Infrared, and is nowhere in the hub's records.
	var envReq struct{ Secrets []secretSet }
	json.Unmarshal(th.api.bodies["PUT /api/v1/orgs/acme/products/my-world/zones/my-world-production/env"], &envReq)
	if len(envReq.Secrets) != 1 || envReq.Secrets[0].Name != "ADMIN_TOKEN" || len(envReq.Secrets[0].Value) != 48 {
		t.Fatalf("secrets sent: %+v", envReq.Secrets)
	}
	if !strings.Contains(w.Body.String(), envReq.Secrets[0].Value) {
		t.Error("the person is shown the token that was set")
	}
	saved, _ := os.ReadFile(filepath.Join(th.dir, "installs.json"))
	if strings.Contains(string(saved), envReq.Secrets[0].Value) || strings.Contains(string(saved), "person-token") {
		t.Fatal("the records hold a secret or the person's token")
	}
	// The product's spec is the manifest's, with the zone's ports.
	var prodReq struct {
		Name string
		Spec map[string]any
	}
	json.Unmarshal(th.api.bodies["POST /api/v1/orgs/acme/products"], &prodReq)
	if b, _ := json.Marshal(prodReq.Spec); !strings.Contains(string(b), `"proxyProtocol":true`) || !strings.Contains(string(b), `"secretEnv":[{"name":"ADMIN_TOKEN"}]`) {
		t.Errorf("spec: %s", b)
	}
	// The world's page reads what runs, links the admin, and sets the game's address once Infrared gives one.
	page = th.do("GET", "/orgs/acme/worlds/my-world", nil, true).Body.String()
	for _, s := range []string{"https://my-world.acme.example.cloud/admin", "net.acme.example.cloud", "Give it a site"} {
		if !strings.Contains(page, s) {
			t.Errorf("the world's page lacks %q", s)
		}
	}
	env := th.api.env["my-world-production"]
	found := false
	for _, e := range env.Env {
		if e.Name == "GAME_ADDRESS" && e.Value == "net.acme.example.cloud" {
			found = true
		}
	}
	if !found || len(env.Secrets) != 1 {
		t.Errorf("GAME_ADDRESS should be set and the secret kept: %+v", env)
	}
	var keep struct{ Secrets []map[string]any }
	json.Unmarshal(th.api.bodies["PUT /api/v1/orgs/acme/products/my-world/zones/my-world-production/env"], &keep)
	if _, hasValue := keep.Secrets[0]["value"]; hasValue {
		t.Error("setting GAME_ADDRESS should send the secret by name alone, keeping its value")
	}
	// One world on the free plan.
	if w := th.do("POST", "/orgs/acme/worlds", installForm("name", "second"), true); w.Code != http.StatusUnprocessableEntity && w.Code != http.StatusConflict {
		t.Errorf("a second world on the free plan: %d", w.Code)
	}
}

func TestAddTheShowcaseSite(t *testing.T) {
	th := newTestHub(t)
	th.signIn()
	th.do("POST", "/orgs/acme/worlds", installForm(), true)
	waitFor(t, "the world", func() bool { return th.store.view("acme").find("my-world", "server").State == "installed" })
	if w := th.do("POST", "/orgs/acme/worlds/my-world/site", url.Values{}, true); w.Code != http.StatusSeeOther {
		t.Fatalf("site: %d %s", w.Code, w.Body)
	}
	waitFor(t, "the site", func() bool {
		p := th.store.view("acme").find("my-world", "site")
		return p != nil && p.State != "installing"
	})
	if p := th.store.view("acme").find("my-world", "site"); p.State != "installed" || p.Repo != "acme-gh/my-world-site" {
		t.Fatalf("site record: %+v", p)
	}
	// The site's zip: the showcase server's two files at the top, and the hub's own files.
	zipBody := th.api.bodies["POST /api/v1/orgs/acme/repos/my-world-site/starter"]
	zr, err := zip.NewReader(bytes.NewReader(zipBody), int64(len(zipBody)))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		files[f.Name] = string(b)
	}
	for _, want := range []string{"main.go", "go.mod", "site/index.html", "media.json", "world.json", "README.md", ".gitignore"} {
		if _, ok := files[want]; !ok {
			t.Errorf("the site's zip lacks %s: %v", want, files)
		}
	}
	if _, ok := files["showcase/words.py"]; ok || len(files) != 7 {
		t.Errorf("the site's zip takes only the files named: %d", len(files))
	}
	if !strings.Contains(files["site/index.html"], "Cr&egrave;me Island") && !strings.Contains(files["site/index.html"], "Crème Island") {
		t.Errorf("index: %s", files["site/index.html"])
	}
	var world map[string]any
	if err := json.Unmarshal([]byte(files["world.json"]), &world); err != nil {
		t.Fatalf("world.json: %v\n%s", err, files["world.json"])
	}
	if world["site_repo"] != "acme-gh/my-world-site" || world["admin"].(map[string]any)["url"] != "https://my-world.acme.example.cloud" {
		t.Errorf("world.json: %v", world)
	}
	if w := th.do("POST", "/orgs/acme/worlds/my-world/site", url.Values{}, true); w.Code == http.StatusSeeOther {
		t.Error("a second site for one world")
	}
}

func TestAFailedStepStopsAndSaysSo(t *testing.T) {
	th := newTestHub(t)
	th.signIn()
	th.api.products["my-world"] = false
	th.api.repos = append(th.api.repos, repo{Owner: "acme-gh", Name: "taken"})
	w := th.do("POST", "/orgs/acme/worlds", installForm("name", "taken"), true)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "acme-gh/taken. Pick another") {
		t.Fatalf("a repo name in use: %d", w.Code)
	}
	f := false
	th.api.public = &f
	w = th.do("POST", "/orgs/acme/worlds", installForm(), true)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "behind Infrared sign-in") {
		t.Fatalf("a public zone in an org that refuses them: %d %s", w.Code, w.Body)
	}
	form := installForm()
	form.Del("public")
	if w := th.do("POST", "/orgs/acme/worlds", form, true); w.Code != http.StatusAccepted {
		t.Fatalf("a world behind sign-in: %d %s", w.Code, w.Body)
	}
	waitFor(t, "the install", func() bool { return th.store.view("acme").find("my-world", "server").State == "installed" })
}

func TestDryRunListsTheCalls(t *testing.T) {
	th := newTestHub(t)
	st, _ := loadStack("world")
	vals, _ := st.values(map[string]string{"name": "my-world", "title": "T", "operators": "Steve", "network": "on"})
	vals["Org"], vals["HubURL"] = "acme", "https://hub.example.org"
	r, _ := st.render(vals)
	pc, _ := r.piece("server")
	c := th.hub.in.client("person-token")
	ck := th.hub.in.preflight(t.Context(), c, "acme", r, pc, nil)
	if len(ck.Problems) != 0 {
		t.Fatalf("problems: %v", ck.Problems)
	}
	calls := th.hub.in.calls("acme", pc, ck, true)
	if len(calls) != 5 || calls[2].Path != "/v1/orgs/acme/network-service" {
		t.Fatalf("calls: %s", toJSON(calls))
	}
	if !strings.Contains(toJSON(calls), `"value": "<generated, shown to the person once>"`) {
		t.Error("a dry run shows no secret")
	}
	if got := th.api.saw("P"); len(got) != 0 {
		t.Errorf("a preflight wrote: %v", got)
	}
}
