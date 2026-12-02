package constitution

import (
	"fmt"
	"slices"
)

// Deploy triggers a line may switch on: three ways to notice a deployable
// master, all feeding one deploy path.
const (
	DeployTriggerHook    = "hook"    // ref-update hook on the line remote
	DeployTriggerWebhook = "webhook" // signed push webhook, such as GitHub's
	DeployTriggerTimer   = "timer"   // systemd timer polling the refs
)

// DeployTriggers lists every trigger a line may enable.
var DeployTriggers = []string{DeployTriggerHook, DeployTriggerWebhook, DeployTriggerTimer}

// Deploys is the line's continuous-deploy policy. Optional: absent means no
// trigger is on and no deploy is noticed.
type Deploys struct {
	// Triggers names the enabled triggers; each must be in DeployTriggers.
	Triggers []string `toml:"triggers"`
}

// TriggerEnabled reports whether the line allows trigger to notice a deploy.
func (d Deploys) TriggerEnabled(trigger string) bool {
	return slices.Contains(d.Triggers, trigger)
}

func (d Deploys) validate() error {
	for _, t := range d.Triggers {
		if !slices.Contains(DeployTriggers, t) {
			return fmt.Errorf("deploys.triggers %q: want one of %v", t, DeployTriggers)
		}
	}
	return nil
}
