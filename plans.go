package main

import "fmt"

// Plans and entitlements. Everything is free today and there is one plan,
// free. The hub is shaped so that billing can come later without changing an
// install: every install record names the plan its org is on, every action
// that makes something asks the org's entitlements first, and the plan an org
// is on comes from a billing source. The only source today is freeBilling,
// which puts every org on free. A paid plan would add a plan here and a
// source that reads what the org bought; no payment code path exists now.

type entitlements struct {
	Worlds        int  `json:"worlds"`        // worlds the org may have installed at once
	ShowcaseSites int  `json:"showcaseSites"` // showcase sites, one a world at most
	Scenarios     bool `json:"scenarios"`     // scenarios in a world (not built yet)
}

type plan struct {
	ID           string       `json:"id"`
	Name         string       `json:"name"`
	MonthlyCents int          `json:"monthlyCents"`
	Entitlements entitlements `json:"entitlements"`
	// What the plan does not cover, which the person's org pays to Infrared's
	// operator itself: compute and add-ons such as the network service.
	Excludes string `json:"excludes"`
}

var plans = map[string]plan{
	"free": {
		ID:   "free",
		Name: "Free",
		// One world an org: an org's network service gives the game's port
		// 25565 to one zone, so a second world would need another port.
		Entitlements: entitlements{Worlds: 1, ShowcaseSites: 1},
		Excludes:     "What the world runs on in your org (Infrared's own pricing), and the network service when you turn it on.",
	},
}

// billing says which plan an org is on.
type billing interface {
	planFor(org string) plan
}

type freeBilling struct{}

func (freeBilling) planFor(string) plan { return plans["free"] }

// allow says whether an org's plan lets it have one more of what.
func allow(pl plan, rec *orgRecord, what string) error {
	switch what {
	case "world":
		if n := rec.count("server"); n >= pl.Entitlements.Worlds {
			return fmt.Errorf("the %s plan has %d world an org, and %s has %d", pl.Name, pl.Entitlements.Worlds, rec.Org, n)
		}
	case "site":
		if n := rec.count("site"); n >= pl.Entitlements.ShowcaseSites*max(pl.Entitlements.Worlds, 1) {
			return fmt.Errorf("the %s plan has %d showcase site a world", pl.Name, pl.Entitlements.ShowcaseSites)
		}
	case "scenarios":
		if !pl.Entitlements.Scenarios {
			return fmt.Errorf("scenarios are not part of the %s plan yet", pl.Name)
		}
	default:
		return fmt.Errorf("no entitlement %q", what)
	}
	return nil
}
