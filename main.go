// worldkeep is the install hub for the world stack: a person signs in with
// their own Infrared token, picks an org they are an org admin of, and the hub
// installs a world server there (and on demand its showcase site) through the
// Infrared API, as them. See README.md.
package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

//go:embed web
var webFS embed.FS

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "plan" {
		os.Exit(planCmd(os.Args[2:]))
	}
	dir := envOr("DATA_DIR", "/data")
	st, err := openStore(dir)
	if err != nil {
		log.Fatalf("the install records in %s: %v", dir, err)
	}
	seal, err := newSealer(os.Getenv("HUB_SESSION_KEY"))
	if err != nil {
		log.Fatal(err)
	}
	public := strings.TrimRight(envOr("PUBLIC_URL", "https://worldkeep.stw.darkshift.cloud"), "/")
	api := envOr("INFRARED_API", "https://infrared.darkshift.io/api")
	h := &hub{
		in:         &installer{apiBase: api, hubURL: public, hc: &http.Client{Timeout: 2 * time.Minute}, store: st, billing: freeBilling{}, now: time.Now},
		seal:       seal,
		public:     public,
		infraredUI: strings.TrimSuffix(api, "/api"),
	}
	addr := ":" + envOr("PORT", "8080")
	log.Printf("worldkeep on %s, installing through %s", addr, api)
	srv := &http.Server{Addr: addr, Handler: h.routes(), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

// planCmd is `worldkeep plan`: an install from the command line, with the
// token in INFRARED_TOKEN (or a file named by -token-file). By default it is a
// dry run: it reads what an install needs with the token, builds the
// template's zip, optionally has Infrared check that zip against an existing
// repo (-check-repo, which commits nothing), and prints every request an
// install would send, secrets left out. With -run it installs.
func planCmd(args []string) int {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	org := fs.String("org", "", "the org to install into")
	piece := fs.String("piece", "server", "the stack's piece: server, or site for a world the hub installed")
	api := fs.String("api", envOr("INFRARED_API", "https://infrared.darkshift.io/api"), "the Infrared API")
	hubURL := fs.String("hub", "https://worldkeep.stw.darkshift.cloud", "the hub's address, for the links an install sets")
	tokenFile := fs.String("token-file", "", "a file holding the token, else INFRARED_TOKEN")
	checkRepo := fs.String("check-repo", "", "an existing repo of the org to have Infrared check the template's zip against, committing nothing")
	run := fs.Bool("run", false, "install, not a dry run")
	st, err := loadStack(currentStack)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	form := map[string]*string{}
	boolFlags := map[string]*bool{}
	for _, in := range st.Inputs {
		if in.Kind == "bool" {
			def, _ := in.Default.(bool)
			boolFlags[in.Key] = fs.Bool(in.Key, def, in.Label)
			continue
		}
		form[in.Key] = fs.String(in.Key, "", in.Label)
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	token := os.Getenv("INFRARED_TOKEN")
	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		token = strings.TrimSpace(string(b))
	}
	if token == "" || *org == "" {
		fmt.Fprintln(os.Stderr, "plan needs -org and a token (INFRARED_TOKEN or -token-file)")
		return 2
	}
	values := map[string]string{}
	for k, v := range form {
		values[k] = *v
	}
	for k, b := range boolFlags {
		values[k] = fmt.Sprint(*b)
	}
	vals, err := st.values(values)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	vals["Org"], vals["HubURL"], vals["Owner"], vals["AdminURL"] = *org, *hubURL, "", ""
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	c := newInfrared(*api, token)
	if *piece == "site" {
		if repos, err := c.repos(ctx, *org); err == nil && len(repos) > 0 {
			vals["Owner"] = repos[0].Owner
		}
	}
	r, err := st.render(vals)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	pc, ok := r.piece(*piece)
	if !ok {
		fmt.Fprintf(os.Stderr, "no piece %q\n", *piece)
		return 2
	}
	dir, _ := os.MkdirTemp("", "worldkeep-plan")
	in := &installer{apiBase: *api, hubURL: *hubURL, hc: &http.Client{Timeout: 2 * time.Minute}, billing: freeBilling{}, now: time.Now}
	in.store, _ = openStore(dir)
	ck := in.preflight(ctx, c, *org, r, pc, nil)
	fmt.Printf("# Preflight in %s, as the token's owner (role %q)\n", *org, ck.Role)
	for _, p := range ck.Problems {
		fmt.Println("problem:", p)
	}
	for _, n := range ck.Notes {
		fmt.Println("note:", n)
	}
	zip, err := templateZip(ctx, in.hc, r, pc)
	if err != nil {
		fmt.Println("problem: the template's zip:", err)
		return 1
	}
	fmt.Printf("# The template's zip: %s@%s, %d bytes\n", pc.Template.Repo, pc.Template.Ref, len(zip))
	if *checkRepo != "" {
		res, err := c.uploadStarter(ctx, *org, *checkRepo, zip, true)
		if err != nil {
			fmt.Println("problem: Infrared's check of the zip:", err)
			return 1
		}
		fmt.Printf("# Infrared checked the zip against %s, committing nothing: %d files, kind %q, withheld %v\n", *checkRepo, res.Files, res.Kind, res.Withheld)
	}
	fmt.Println("# The requests an install sends, in order")
	fmt.Println(toJSON(in.calls(*org, pc, ck, wantsNetwork(r))))
	if len(ck.Problems) > 0 {
		return 1
	}
	if !*run {
		fmt.Println("# A dry run: nothing was made. -run installs.")
		return 0
	}
	me, _ := c.me(ctx)
	world, _ := vals["Name"].(string)
	secrets, err := in.begin(*org, world, me.User, r, pc)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := in.run(ctx, c, *org, world, r, pc, secrets); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for name, v := range secrets {
		path := fmt.Sprintf("%s/%s-%s", dir, world, strings.ToLower(name))
		os.WriteFile(path, []byte(v+"\n"), 0o600)
		fmt.Printf("# %s is in %s (mode 600): move it to a password manager and delete the file\n", name, path)
	}
	fmt.Println(toJSON(in.store.view(*org)))
	return 0
}
