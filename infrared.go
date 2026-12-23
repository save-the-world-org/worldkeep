package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// infrared is the Infrared API, called as one person: with the token they
// gave the hub, never with a credential of the hub's own. Everything an
// install makes is made by them, recorded as theirs, and limited to what
// their role in the org allows.
type infrared struct {
	base  string // such as https://infrared.darkshift.io/api
	token string
	http  *http.Client
}

func newInfrared(base, token string) *infrared {
	return &infrared{base: strings.TrimRight(base, "/"), token: token, http: &http.Client{Timeout: 2 * time.Minute}}
}

// apiError is a refusal from the API, with its RFC 9457 title and detail.
type apiError struct {
	Method, Path string
	Status       int
	Title        string `json:"title"`
	Detail       string `json:"detail"`
}

func (e *apiError) Error() string {
	msg := e.Detail
	if msg == "" {
		msg = e.Title
	}
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("%s %s: %d %s", e.Method, e.Path, e.Status, msg)
}

func statusOf(err error) int {
	var e *apiError
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

func (c *infrared) do(ctx context.Context, method, path, contentType string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "worldkeep")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		e := &apiError{Method: method, Path: path, Status: resp.StatusCode}
		json.Unmarshal(raw, e)
		return e
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (c *infrared) json(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	ct := ""
	if in != nil {
		ct = "application/json"
	}
	return c.do(ctx, method, path, ct, body, out)
}

func p(parts ...string) string {
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return "/" + strings.Join(parts, "/")
}

// The calls an install uses, and the parts of their answers it reads.

type me struct {
	Kind          string `json:"kind"`
	User          string `json:"user"`
	DisplayName   string `json:"displayName"`
	TokenName     string `json:"tokenName"`
	PlatformAdmin bool   `json:"platformAdmin"`
	Roles         []struct {
		Org  string `json:"org"`
		Role string `json:"role"`
	} `json:"roles"`
}

// orgsAdmin are the orgs the person is an org admin of: making a repo and a
// Product needs that role. Sorted as the API lists roles.
func (m me) orgsAdmin() []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range m.Roles {
		if r.Role == "org-admin" && !seen[r.Org] {
			seen[r.Org] = true
			out = append(out, r.Org)
		}
	}
	return out
}

func (m me) role(org string) string {
	for _, r := range m.Roles {
		if r.Org == org {
			return r.Role
		}
	}
	return ""
}

func (c *infrared) me(ctx context.Context) (me, error) {
	var m me
	err := c.json(ctx, "GET", "/v1/auth/me", nil, &m)
	return m, err
}

type orgInfo struct {
	Name string `json:"name"`
	Spec struct {
		Limits *struct {
			Products           *int  `json:"products"`
			PublicEnvironments *bool `json:"publicEnvironments"`
		} `json:"limits"`
	} `json:"spec"`
	Status struct {
		AddressLabel string `json:"addressLabel"`
	} `json:"status"`
}

func (c *infrared) org(ctx context.Context, org string) (orgInfo, error) {
	var o orgInfo
	err := c.json(ctx, "GET", "/v1/orgs"+p(org), nil, &o)
	return o, err
}

type repo struct {
	Owner   string `json:"owner"`
	Name    string `json:"name"`
	Private bool   `json:"private"`
	URL     string `json:"url"`
	Product string `json:"product"`
}

func (c *infrared) repos(ctx context.Context, org string) ([]repo, error) {
	var out struct {
		Repos []repo `json:"repos"`
	}
	err := c.json(ctx, "GET", "/v1/orgs"+p(org)+"/repos", nil, &out)
	return out.Repos, err
}

type newRepo struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Private     bool   `json:"private"`
}

func (c *infrared) createRepo(ctx context.Context, org string, r newRepo) (repo, error) {
	var out repo
	err := c.json(ctx, "POST", "/v1/orgs"+p(org)+"/repos", r, &out)
	return out, err
}

type starterResult struct {
	Commit    string   `json:"commit"`
	Files     int      `json:"files"`
	Kind      string   `json:"kind"`
	Withheld  []string `json:"withheld"`
	SecretEnv []string `json:"secretEnv"`
	Note      string   `json:"note"`
}

// uploadStarter commits a zip's files to a repo that has only its first
// commit. With check it commits nothing and says what an upload would do.
func (c *infrared) uploadStarter(ctx context.Context, org, repoName string, zip []byte, check bool) (starterResult, error) {
	var out starterResult
	path := "/v1/orgs" + p(org) + "/repos" + p(repoName) + "/starter"
	if check {
		path += "?check=true"
	}
	err := c.do(ctx, "POST", path, "application/zip", bytes.NewReader(zip), &out)
	return out, err
}

type product struct {
	Name       string `json:"name"`
	Generation int64  `json:"generation"`
	Deleting   bool   `json:"deleting"`
}

// product reads a Product, nil when there is none.
func (c *infrared) product(ctx context.Context, org, name string) (*product, error) {
	var out product
	err := c.json(ctx, "GET", "/v1/orgs"+p(org)+"/products"+p(name), nil, &out)
	if statusOf(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *infrared) createProduct(ctx context.Context, org, name string, spec map[string]any) (product, error) {
	var out product
	err := c.json(ctx, "POST", "/v1/orgs"+p(org)+"/products", map[string]any{"name": name, "spec": spec}, &out)
	return out, err
}

type envVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type secretSet struct {
	Name  string `json:"name"`
	Value string `json:"value,omitempty"` // empty keeps the stored value
}

type zoneEnv struct {
	Generation int64    `json:"generation"`
	Env        []envVar `json:"env"`
	Secrets    []struct {
		Name string `json:"name"`
	} `json:"secrets"`
}

func (c *infrared) zoneEnv(ctx context.Context, org, prod, zone string) (zoneEnv, error) {
	var out zoneEnv
	err := c.json(ctx, "GET", "/v1/orgs"+p(org)+"/products"+p(prod)+"/zones"+p(zone)+"/env", nil, &out)
	return out, err
}

// putZoneEnv replaces a zone's variables: every plain one with its value,
// every secret by name (a secret sent without a value keeps its own).
func (c *infrared) putZoneEnv(ctx context.Context, org, prod, zone string, generation int64, env []envVar, secrets []secretSet) error {
	body := map[string]any{"env": env, "secrets": secrets}
	if generation > 0 {
		body["generation"] = generation
	}
	return c.json(ctx, "PUT", "/v1/orgs"+p(org)+"/products"+p(prod)+"/zones"+p(zone)+"/env", body, nil)
}

type networkService struct {
	Enabled   bool     `json:"enabled"`
	Available bool     `json:"available"`
	Phase     string   `json:"phase"`
	Notice    string   `json:"notice"`
	Addresses []string `json:"addresses"`
	Ports     []struct {
		Zone          string `json:"zone"`
		Name          string `json:"name"`
		Protocol      string `json:"protocol"`
		State         string `json:"state"`
		Hostname      string `json:"hostname"`
		Address       string `json:"address"`
		ReachablePort int    `json:"reachablePort"`
		Message       string `json:"message"`
	} `json:"ports"`
}

// gameAddress is where players connect to a zone's TCP port: the entry's name
// where the install gives one, else its address, with the port when it is
// not the game's own 25565.
func (n networkService) gameAddress(zone string) string {
	for _, pt := range n.Ports {
		if pt.Zone != zone || pt.Protocol != "TCP" || pt.State != "Serving" {
			continue
		}
		host := pt.Hostname
		if host == "" {
			host = pt.Address
		}
		if host == "" && len(n.Addresses) > 0 {
			host = n.Addresses[0]
		}
		if host == "" {
			return ""
		}
		if pt.ReachablePort != 0 && pt.ReachablePort != 25565 {
			return fmt.Sprintf("%s:%d", host, pt.ReachablePort)
		}
		return host
	}
	return ""
}

func (c *infrared) networkService(ctx context.Context, org string) (networkService, error) {
	var out networkService
	err := c.json(ctx, "GET", "/v1/orgs"+p(org)+"/network-service", nil, &out)
	return out, err
}

func (c *infrared) setNetworkService(ctx context.Context, org string, on bool) error {
	return c.json(ctx, "PUT", "/v1/orgs"+p(org)+"/network-service", map[string]bool{"enabled": on}, nil)
}

type productStatus struct {
	State string `json:"state"`
	Zones []struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		State   string `json:"state"`
		Message string `json:"message"`
	} `json:"zones"`
}

func (c *infrared) productStatus(ctx context.Context, org, name string) (productStatus, error) {
	var out productStatus
	err := c.json(ctx, "GET", "/v1/orgs"+p(org)+"/products"+p(name)+"/status", nil, &out)
	return out, err
}

type link struct {
	Kind   string `json:"kind"`
	Label  string `json:"label"`
	URL    string `json:"url"`
	Access string `json:"access"`
	Zone   string `json:"zone"`
	Note   string `json:"note"`
}

func (c *infrared) links(ctx context.Context, org, name string) ([]link, error) {
	var out []link
	err := c.json(ctx, "GET", "/v1/orgs"+p(org)+"/products"+p(name)+"/links", nil, &out)
	return out, err
}
