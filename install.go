package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// installer puts a stack's pieces into an org through the Infrared API, as
// the person whose token it is given. The API has no single call that
// installs a stack (README, Platform gaps), so it makes each thing in turn,
// records how far it got, and on a failure stops and says what is left: a
// repo or a Product made before the failure stays, named in the record, for
// the person to keep or delete.
type installer struct {
	apiBase string
	hubURL  string
	hc      *http.Client // for the template repos on GitHub
	store   *store
	billing billing
	now     func() time.Time
}

func (in *installer) client(token string) *infrared { return newInfrared(in.apiBase, token) }

// call is one request an install would send, for a dry run's account.
type call struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Body   any    `json:"body,omitempty"`
	Why    string `json:"why"`
}

// check is what a preflight found: problems stop an install, notes do not.
type check struct {
	Role     string         `json:"role"`
	Network  networkService `json:"network"`
	Problems []string       `json:"problems"`
	Notes    []string       `json:"notes"`
}

func (c *check) problem(f string, a ...any) { c.Problems = append(c.Problems, fmt.Sprintf(f, a...)) }
func (c *check) note(f string, a ...any)    { c.Notes = append(c.Notes, fmt.Sprintf(f, a...)) }

func wantsNetwork(r rendered) bool { b, _ := r.Values["Network"].(bool); return b }

func isPublic(pc piece) bool {
	d, _ := pc.Product.Spec["delivery"].(map[string]any)
	zs, _ := d["zones"].([]any)
	for _, z := range zs {
		if m, ok := z.(map[string]any); ok && m["public"] == true {
			return true
		}
	}
	return false
}

func hasPorts(pc piece) bool {
	d, _ := pc.Product.Spec["delivery"].(map[string]any)
	zs, _ := d["zones"].([]any)
	for _, z := range zs {
		if m, ok := z.(map[string]any); ok && m["ports"] != nil {
			return true
		}
	}
	return false
}

// preflight reads what an install needs to be true, with the person's own
// token, and changes nothing.
func (in *installer) preflight(ctx context.Context, c *infrared, org string, r rendered, pc piece, rec *orgRecord) check {
	var ck check
	m, err := c.me(ctx)
	if err != nil {
		ck.problem("Infrared did not accept the token: %v", err)
		return ck
	}
	ck.Role = m.role(org)
	if ck.Role != "org-admin" {
		ck.problem("Making a repository and a Product in %s needs its org-admin role; the token's role there is %q.", org, ck.Role)
	}
	pl := in.billing.planFor(org)
	if rec == nil {
		rec = &orgRecord{Org: org, Plan: pl.ID}
	}
	what := "world"
	if pc.ID != "server" {
		what = pc.ID
	}
	if err := allow(pl, rec, what); err != nil {
		ck.problem("%s.", sentenceCase(err.Error()))
	}
	o, err := c.org(ctx, org)
	if err != nil {
		ck.problem("Reading the org: %v", err)
		return ck
	}
	if o.Spec.Limits != nil && o.Spec.Limits.PublicEnvironments != nil && !*o.Spec.Limits.PublicEnvironments && isPublic(pc) {
		ck.problem("%s keeps its environments behind Infrared sign-in (its plan's limit), so a public zone would be refused. Untick “Anyone with the address”.", org)
	}
	if existing, err := c.product(ctx, org, pc.Product.Name); err != nil {
		ck.problem("Reading the Product %s: %v", pc.Product.Name, err)
	} else if existing != nil {
		ck.problem("%s already has a Product named %s. Pick another short name.", org, pc.Product.Name)
	}
	repos, err := c.repos(ctx, org)
	if err != nil {
		ck.problem("Listing the org's repositories: %v", err)
	}
	for _, rp := range repos {
		if strings.EqualFold(rp.Name, pc.Repo.Name) {
			ck.problem("The org's repositories already have %s/%s. Pick another short name.", rp.Owner, rp.Name)
		}
	}
	ck.note("Zone names are shared across the whole install: %s is checked when the Product is made, and refused (409) if another org has it.", strings.Join(pc.zones(), ", "))
	if hasPorts(pc) {
		ns, err := c.networkService(ctx, org)
		ck.Network = ns
		switch {
		case err != nil:
			ck.problem("Reading the org's network service: %v", err)
		case !ns.Available:
			ck.problem("This Infrared install has no network service, so players could not join from the game. Untick “Players join from the game”.")
		case !ns.Enabled:
			msg := "The install turns on the org's network service, a paid add-on of the hosted plane."
			if ns.Notice != "" {
				msg += " " + ns.Notice
			}
			ck.note("%s", msg)
		}
		for _, pt := range ns.Ports {
			if pt.Protocol == "TCP" && pt.Zone != "" && !slices.Contains(pc.zones(), pt.Zone) {
				ck.problem("Another zone of the org, %s, holds a TCP port on the org's network entry; a second world's game port would be in Conflict.", pt.Zone)
				break
			}
		}
	}
	return ck
}

// calls are the requests an install of a piece sends, in order, with every
// secret's value left out.
func (in *installer) calls(org string, pc piece, ck check, network bool) []call {
	base := "/v1/orgs/" + org
	out := []call{
		{"POST", base + "/repos", pc.Repo, "make the repository in the org's GitHub or Gitea organization"},
		{"POST", base + "/repos/" + pc.Repo.Name + "/starter", fmt.Sprintf("<zip of %s@%s>", pc.Template.Repo, pc.Template.Ref), "commit the template's files as the repository's second commit"},
	}
	if network && hasPorts(pc) && !ck.Network.Enabled {
		out = append(out, call{"PUT", base + "/network-service", map[string]bool{"enabled": true}, "turn on the org's network service, the person's own choice"})
	}
	out = append(out, call{"POST", base + "/products", map[string]any{"name": pc.Product.Name, "spec": pc.Product.Spec}, "make the Product and its zone; Infrared scaffolds the build and starts its first release"})
	for _, z := range pc.zones() {
		var secrets []secretSet
		for _, s := range in.secretsFor(pc) {
			secrets = append(secrets, secretSet{Name: s.Name, Value: "<generated, shown to the person once>"})
		}
		out = append(out, call{"PUT", base + "/products/" + pc.Product.Name + "/zones/" + z + "/env", map[string]any{"env": pc.zoneEnvFromSpec(z), "secrets": secrets}, "set the zone's variables and secret values"})
	}
	return out
}

var currentStack = "world"

func (in *installer) secretsFor(pc piece) []stackSecret {
	s, err := loadStack(currentStack)
	if err != nil {
		return nil
	}
	var out []stackSecret
	for _, sc := range s.Secrets {
		if sc.Piece == pc.ID {
			out = append(out, sc)
		}
	}
	return out
}

func generate(kind string) string {
	n := 24
	if kind == "hex64" {
		n = 32
	}
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// begin records a piece as installing and returns its secrets' values, which
// the caller shows the person once. The record never holds them.
func (in *installer) begin(org, world, by string, r rendered, pc piece) (map[string]string, error) {
	secrets := map[string]string{}
	for _, s := range in.secretsFor(pc) {
		secrets[s.Name] = generate(s.Generate)
	}
	pl := in.billing.planFor(org)
	err := in.store.with(org, pl, func(rec *orgRecord) error {
		what := "world"
		if pc.ID != "server" {
			what = pc.ID
		}
		if err := allow(pl, rec, what); err != nil {
			return err
		}
		if rec.find(world, pc.ID) != nil {
			return fmt.Errorf("%s already has %s's %s", org, world, pc.ID)
		}
		steps := []step{{Name: "Make the repository", State: "pending"}, {Name: "Copy the template", State: "pending"}}
		if wantsNetwork(r) && hasPorts(pc) {
			steps = append(steps, step{Name: "Turn on the network service", State: "pending"})
		}
		steps = append(steps, step{Name: "Make the Product", State: "pending"}, step{Name: "Set the variables and secrets", State: "pending"})
		title, _ := r.Values["Title"].(string)
		rec.Pieces = append(rec.Pieces, &installedPiece{Piece: pc.ID, World: world, Title: title, Product: pc.Product.Name, Zones: pc.zones(),
			State: "installing", Steps: steps, By: by, At: in.now().UTC(), Ref: pc.Template.Ref, Stack: r.Name, Version: r.Version,
			GameAddressVar: pc.GameAddress, Admin: pc.Admin})
		return nil
	})
	return secrets, err
}

func (in *installer) mark(org, world, pieceID, name, state, detail string) {
	in.store.with(org, in.billing.planFor(org), func(rec *orgRecord) error {
		p := rec.find(world, pieceID)
		if p == nil {
			return nil
		}
		for i := range p.Steps {
			if p.Steps[i].Name == name {
				p.Steps[i].State, p.Steps[i].Detail, p.Steps[i].At = state, detail, in.now().UTC()
			}
		}
		switch state {
		case "failed":
			p.State = "failed"
		case "done":
			if !slices.ContainsFunc(p.Steps, func(s step) bool { return s.State != "done" && s.State != "skipped" }) {
				p.State = "installed"
			}
		}
		return nil
	})
}

func (in *installer) setRepo(org, world, pieceID, repo string) {
	in.store.with(org, in.billing.planFor(org), func(rec *orgRecord) error {
		if p := rec.find(world, pieceID); p != nil {
			p.Repo = repo
		}
		return nil
	})
}

// run makes a piece, step by step, with the person's token. It is called
// after begin, in the background: the token lives in memory only for as long
// as this takes.
func (in *installer) run(ctx context.Context, c *infrared, org, world string, r rendered, pc piece, secrets map[string]string) error {
	fail := func(stepName string, err error) error {
		in.mark(org, world, pc.ID, stepName, "failed", err.Error())
		return fmt.Errorf("%s: %w", stepName, err)
	}

	s := "Make the repository"
	in.mark(org, world, pc.ID, s, "running", "")
	made, err := c.createRepo(ctx, org, pc.Repo)
	if err != nil {
		return fail(s, err)
	}
	in.setRepo(org, world, pc.ID, made.Owner+"/"+made.Name)
	in.mark(org, world, pc.ID, s, "done", made.Owner+"/"+made.Name)

	s = "Copy the template"
	in.mark(org, world, pc.ID, s, "running", pc.Template.Repo+"@"+pc.Template.Ref)
	zip, err := templateZip(ctx, in.hc, r, pc)
	if err != nil {
		return fail(s, err)
	}
	res, err := c.uploadStarter(ctx, org, pc.Repo.Name, zip, false)
	if err != nil {
		return fail(s, err)
	}
	in.mark(org, world, pc.ID, s, "done", fmt.Sprintf("%d files from %s@%s, commit %s", res.Files, pc.Template.Repo, pc.Template.Ref, short(res.Commit)))

	if wantsNetwork(r) && hasPorts(pc) {
		s = "Turn on the network service"
		ns, err := c.networkService(ctx, org)
		if err != nil {
			return fail(s, err)
		}
		if ns.Enabled {
			in.mark(org, world, pc.ID, s, "skipped", "it was on already")
		} else {
			in.mark(org, world, pc.ID, s, "running", "")
			if err := c.setNetworkService(ctx, org, true); err != nil {
				return fail(s, err)
			}
			in.mark(org, world, pc.ID, s, "done", "on")
		}
	}

	s = "Make the Product"
	in.mark(org, world, pc.ID, s, "running", "")
	if _, err := c.createProduct(ctx, org, pc.Product.Name, pc.Product.Spec); err != nil {
		return fail(s, err)
	}
	in.mark(org, world, pc.ID, s, "done", pc.Product.Name)

	s = "Set the variables and secrets"
	in.mark(org, world, pc.ID, s, "running", "")
	for _, z := range pc.zones() {
		cur, err := c.zoneEnv(ctx, org, pc.Product.Name, z)
		if err != nil {
			return fail(s, err)
		}
		var set []secretSet
		for _, sc := range in.secretsFor(pc) {
			set = append(set, secretSet{Name: sc.Name, Value: secrets[sc.Name]})
		}
		if err := c.putZoneEnv(ctx, org, pc.Product.Name, z, cur.Generation, pc.zoneEnvFromSpec(z), set); err != nil {
			return fail(s, err)
		}
	}
	in.mark(org, world, pc.ID, s, "done", fmt.Sprintf("%d secret set", len(secrets)))
	return nil
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func sentenceCase(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// liveView is what runs now, read with the person's token.
type liveView struct {
	Product string         `json:"product"`
	State   string         `json:"state"`
	Zones   []liveZone     `json:"zones"`
	Links   []link         `json:"links"`
	Admin   string         `json:"admin,omitempty"`
	Game    string         `json:"game,omitempty"`
	Error   string         `json:"error,omitempty"`
	Record  installedPiece `json:"record"`
}

type liveZone struct {
	Name, Version, State, Message string
}

// live reads a piece's Product as it runs and, for a world whose org's
// network entry has an address for its game port, sets the variable that
// shows players where to join, once.
func (in *installer) live(ctx context.Context, c *infrared, org string, p installedPiece) liveView {
	v := liveView{Product: p.Product, Record: p}
	if p.State != "installed" {
		return v
	}
	st, err := c.productStatus(ctx, org, p.Product)
	if err != nil {
		v.Error = err.Error()
		return v
	}
	v.State = st.State
	for _, z := range st.Zones {
		v.Zones = append(v.Zones, liveZone{z.Name, z.Version, z.State, z.Message})
	}
	if ls, err := c.links(ctx, org, p.Product); err == nil {
		v.Links = ls
		for _, l := range ls {
			if l.Kind == "zone" && p.Admin != "" && strings.HasPrefix(l.URL, "https://") {
				v.Admin = strings.TrimRight(l.URL, "/") + p.Admin
				break
			}
		}
	}
	if p.GameAddressVar != "" {
		ns, err := c.networkService(ctx, org)
		if err == nil && len(p.Zones) > 0 {
			v.Game = ns.gameAddress(p.Zones[0])
		}
		if v.Game != "" && v.Game != p.GameAddress {
			if err := in.setVar(ctx, c, org, p.Product, p.Zones[0], p.GameAddressVar, v.Game); err == nil {
				in.store.with(org, in.billing.planFor(org), func(rec *orgRecord) error {
					if q := rec.find(p.World, p.Piece); q != nil {
						q.GameAddress = v.Game
					}
					return nil
				})
			}
		}
	}
	return v
}

// setVar sets one plain variable of a zone and keeps every other variable
// and every secret as it is.
func (in *installer) setVar(ctx context.Context, c *infrared, org, prod, zone, name, value string) error {
	cur, err := c.zoneEnv(ctx, org, prod, zone)
	if err != nil {
		return err
	}
	env := []envVar{}
	found := false
	for _, e := range cur.Env {
		if e.Name == name {
			e.Value, found = value, true
		}
		env = append(env, e)
	}
	if !found {
		env = append(env, envVar{Name: name, Value: value})
	}
	var keep []secretSet
	for _, s := range cur.Secrets {
		keep = append(keep, secretSet{Name: s.Name})
	}
	return c.putZoneEnv(ctx, org, prod, zone, cur.Generation, env, keep)
}

func toJSON(v any) string {
	var b strings.Builder
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	e.Encode(v)
	return strings.TrimSpace(b.String())
}
