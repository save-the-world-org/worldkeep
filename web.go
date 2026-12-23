package main

import (
	"context"
	"encoding/json"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type hub struct {
	in         *installer
	seal       *sealer
	public     string // the hub's own https:// address
	infraredUI string // where a person mints a token
}

var orgPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

func (h *hub) routes() *http.ServeMux {
	m := http.NewServeMux()
	m.HandleFunc("GET /{$}", h.home)
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	m.HandleFunc("GET /plans.json", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, plans) })
	m.HandleFunc("GET /stacks/{file}", h.stackJSON)
	m.HandleFunc("POST /signin", h.signIn)
	m.HandleFunc("POST /signout", func(w http.ResponseWriter, r *http.Request) {
		if !h.sameOrigin(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		clearSession(w)
		http.Redirect(w, r, "/", http.StatusSeeOther)
	})
	m.HandleFunc("GET /orgs/{org}", h.signedIn(h.orgPage))
	m.HandleFunc("POST /orgs/{org}/worlds", h.signedIn(h.install))
	m.HandleFunc("GET /orgs/{org}/worlds/{world}", h.signedIn(h.worldPage))
	m.HandleFunc("GET /orgs/{org}/worlds/{world}/status.json", h.signedIn(h.worldJSON))
	m.HandleFunc("POST /orgs/{org}/worlds/{world}/site", h.signedIn(h.addSite))
	return m
}

// sameOrigin refuses a form posted from another site: the session cookie is
// SameSite=Lax as well.
func (h *hub) sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		o = r.Header.Get("Referer")
	}
	u, err := url.Parse(o)
	return err == nil && u.Host != "" && u.Host == r.Host
}

type ctxKey struct{}

type who struct {
	session
	me  me
	api *infrared
	org string
}

// signedIn reads the session, asks Infrared who the token is now (a revoked
// token, or a role taken away, ends here), and for an org page checks that
// the person is that org's org-admin.
func (h *hub) signedIn(next func(http.ResponseWriter, *http.Request, who)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && !h.sameOrigin(r) {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		s, ok := h.seal.get(r)
		if !ok {
			http.Redirect(w, r, "/?next="+url.QueryEscape(r.URL.Path), http.StatusSeeOther)
			return
		}
		c := h.in.client(s.Token)
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		m, err := c.me(ctx)
		if statusOf(err) == http.StatusUnauthorized {
			clearSession(w)
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		if err != nil {
			h.page(w, http.StatusBadGateway, "error", map[string]any{"Error": "Infrared did not answer: " + err.Error()})
			return
		}
		org := r.PathValue("org")
		if !orgPattern.MatchString(org) || m.role(org) != "org-admin" {
			h.page(w, http.StatusForbidden, "error", map[string]any{"Error": "You are not an org admin of " + org + ", so the hub cannot install there for you."})
			return
		}
		next(w, r, who{session: s, me: m, api: c, org: org})
	}
}

func (h *hub) home(w http.ResponseWriter, r *http.Request) {
	data := map[string]any{"Plans": plans, "InfraredUI": h.infraredUI}
	if s, ok := h.seal.get(r); ok {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		if m, err := h.in.client(s.Token).me(ctx); err == nil {
			data["Me"] = m
			var orgs []map[string]any
			for _, o := range m.orgsAdmin() {
				rec := h.in.store.view(o)
				var worlds []string
				if rec != nil {
					worlds = rec.worlds()
				}
				orgs = append(orgs, map[string]any{"Name": o, "Worlds": worlds, "Plan": h.in.billing.planFor(o)})
			}
			data["Orgs"] = orgs
		}
	}
	h.page(w, http.StatusOK, "home", data)
}

func (h *hub) stackJSON(w http.ResponseWriter, r *http.Request) {
	name, ok := strings.CutSuffix(r.PathValue("file"), ".json")
	s, err := loadStack(name)
	if !ok || !orgPattern.MatchString(name) || err != nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, map[string]any{"name": s.Name, "title": s.Title, "version": s.Version, "summary": s.Summary, "inputs": s.Inputs, "pieces": s.Pieces})
}

func (h *hub) signIn(w http.ResponseWriter, r *http.Request) {
	if !h.sameOrigin(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	token := strings.TrimSpace(r.FormValue("token"))
	if token == "" || len(token) > 512 {
		h.page(w, http.StatusBadRequest, "home", map[string]any{"Error": "Paste an Infrared API token.", "Plans": plans, "InfraredUI": h.infraredUI})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	m, err := h.in.client(token).me(ctx)
	if err != nil {
		h.page(w, http.StatusUnauthorized, "home", map[string]any{"Error": "Infrared did not accept that token.", "Plans": plans, "InfraredUI": h.infraredUI})
		return
	}
	if len(m.orgsAdmin()) == 0 {
		h.page(w, http.StatusForbidden, "home", map[string]any{"Error": "That token is an org admin of no org, and installing makes a repository and a Product, which needs that role.", "Plans": plans, "InfraredUI": h.infraredUI})
		return
	}
	if err := h.seal.set(w, session{Token: token, User: m.User, Name: m.DisplayName, Expires: time.Now().Add(sessionFor)}); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	next := r.FormValue("next")
	if !strings.HasPrefix(next, "/orgs/") {
		next = "/"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (h *hub) orgPage(w http.ResponseWriter, r *http.Request, u who) {
	st, _ := loadStack(currentStack)
	rec := h.in.store.view(u.org)
	pl := h.in.billing.planFor(u.org)
	data := map[string]any{"Org": u.org, "Me": u.me, "Stack": st, "Plan": pl, "Record": rec}
	if rec == nil || allow(pl, rec, "world") == nil {
		data["CanInstall"] = true
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		if ns, err := u.api.networkService(ctx, u.org); err == nil {
			data["Network"] = ns
		}
	}
	h.page(w, http.StatusOK, "org", data)
}

func (h *hub) install(w http.ResponseWriter, r *http.Request, u who) {
	st, err := loadStack(currentStack)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	form := map[string]string{}
	r.ParseForm()
	for _, in := range st.Inputs {
		if v, ok := r.PostForm[in.Key]; ok {
			form[in.Key] = strings.Join(v, ",")
		} else if in.Kind == "bool" {
			form[in.Key] = "" // a checkbox left unticked is false, not the default
		}
	}
	back := func(code int, errs []string, notes []string) {
		h.page(w, code, "org", map[string]any{"Org": u.org, "Me": u.me, "Stack": st, "Plan": h.in.billing.planFor(u.org),
			"Record": h.in.store.view(u.org), "CanInstall": true, "Errors": errs, "Notes": notes, "Form": form})
	}
	if r.PostFormValue("eula") != "on" {
		back(http.StatusUnprocessableEntity, []string{"The server accepts Minecraft's End User License Agreement for you: read it and tick the box."}, nil)
		return
	}
	vals, err := st.values(form)
	if err != nil {
		back(http.StatusUnprocessableEntity, []string{err.Error() + "."}, nil)
		return
	}
	vals["Org"], vals["HubURL"] = u.org, h.public
	rd, err := st.render(vals)
	if err != nil {
		back(http.StatusInternalServerError, []string{err.Error()}, nil)
		return
	}
	pc, _ := rd.piece("server")
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	ck := h.in.preflight(ctx, u.api, u.org, rd, pc, h.in.store.view(u.org))
	if len(ck.Problems) > 0 || (wantsNetwork(rd) && !ck.Network.Enabled && r.PostFormValue("pay") != "on") {
		errs := ck.Problems
		if len(errs) == 0 {
			errs = []string{"Turning on the network service is a cost to your org: read the note below and tick the box to agree, or untick “Players join from the game”."}
		}
		back(http.StatusUnprocessableEntity, errs, ck.Notes)
		return
	}
	world := vals["Name"].(string)
	secrets, err := h.in.begin(u.org, world, u.User, rd, pc)
	if err != nil {
		back(http.StatusConflict, []string{sentenceCase(err.Error()) + "."}, nil)
		return
	}
	go func(token string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if err := h.in.run(ctx, h.in.client(token), u.org, world, rd, pc, secrets); err != nil {
			log.Printf("install %s/%s: %v", u.org, world, err)
		}
	}(u.Token)
	var shown []map[string]string
	for _, s := range h.in.secretsFor(pc) {
		shown = append(shown, map[string]string{"Name": s.Name, "Value": secrets[s.Name], "Show": s.Show})
	}
	w.Header().Set("Cache-Control", "no-store")
	h.page(w, http.StatusAccepted, "started", map[string]any{"Org": u.org, "World": world, "Secrets": shown, "Me": u.me})
}

func (h *hub) worldData(r *http.Request, u who) (map[string]any, bool) {
	world := r.PathValue("world")
	rec := h.in.store.view(u.org)
	if rec == nil || rec.find(world, "server") == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	data := map[string]any{"Org": u.org, "World": world, "Me": u.me, "Plan": h.in.billing.planFor(u.org)}
	server := h.in.live(ctx, u.api, u.org, *rec.find(world, "server"))
	data["Server"] = server
	if p := rec.find(world, "site"); p != nil {
		data["Site"] = h.in.live(ctx, u.api, u.org, *p)
	} else if server.Record.State == "installed" && allow(h.in.billing.planFor(u.org), rec, "site") == nil {
		data["CanAddSite"] = true
	}
	return data, true
}

func (h *hub) worldPage(w http.ResponseWriter, r *http.Request, u who) {
	data, ok := h.worldData(r, u)
	if !ok {
		h.page(w, http.StatusNotFound, "error", map[string]any{"Error": "The hub installed no world named " + r.PathValue("world") + " in " + u.org + "."})
		return
	}
	h.page(w, http.StatusOK, "world", data)
}

func (h *hub) worldJSON(w http.ResponseWriter, r *http.Request, u who) {
	data, ok := h.worldData(r, u)
	if !ok {
		http.NotFound(w, r)
		return
	}
	delete(data, "Me")
	writeJSON(w, data)
}

func (h *hub) addSite(w http.ResponseWriter, r *http.Request, u who) {
	world := r.PathValue("world")
	rec := h.in.store.view(u.org)
	if rec == nil || rec.find(world, "server") == nil {
		http.NotFound(w, r)
		return
	}
	srv := rec.find(world, "server")
	st, _ := loadStack(currentStack)
	// The site is rendered with the world's own name and the org's facts.
	vals := map[string]any{"Name": world, "Title": srv.Title, "Operators": "x", "Network": false, "Bedrock": false, "Public": true, "Org": u.org, "HubURL": h.public}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	vals["AdminURL"] = ""
	if lv := h.in.live(ctx, u.api, u.org, *srv); lv.Admin != "" {
		vals["AdminURL"] = strings.TrimSuffix(lv.Admin, "/admin")
	}
	vals["Owner"] = strings.Split(srv.Repo, "/")[0]
	rd, err := st.render(vals)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	pc, _ := rd.piece("site")
	ck := h.in.preflight(ctx, u.api, u.org, rd, pc, rec)
	if len(ck.Problems) > 0 {
		h.page(w, http.StatusUnprocessableEntity, "error", map[string]any{"Error": strings.Join(ck.Problems, " ")})
		return
	}
	secrets, err := h.in.begin(u.org, world, u.User, rd, pc)
	if err != nil {
		h.page(w, http.StatusConflict, "error", map[string]any{"Error": err.Error()})
		return
	}
	go func(token string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if err := h.in.run(ctx, h.in.client(token), u.org, world, rd, pc, secrets); err != nil {
			log.Printf("site %s/%s: %v", u.org, world, err)
		}
	}(u.Token)
	http.Redirect(w, r, "/orgs/"+u.org+"/worlds/"+world+"#site", http.StatusSeeOther)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func (h *hub) page(w http.ResponseWriter, code int, name string, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; img-src 'self' data:")
	w.WriteHeader(code)
	if err := pages.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("page %s: %v", name, err)
	}
}

var pages = template.Must(template.New("").Funcs(template.FuncMap{
	"ago": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") },
}).ParseFS(webFS, "web/*.html"))
