package core

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// settingsPage is a change of settings as an approver reads it.
type settingsPage struct {
	first bool
	letIn []letIn
	own   []ownProvider
	diffs []SettingDiff
}

// ownProvider is one of ubx's own among the settings after the change.
type ownProvider struct {
	SettingsProvider
	was *SettingsProvider // nil if there was none
}

// letIn is a provider that the change adds, or takes from somewhere else or in
// another version.
type letIn struct {
	SettingsProvider
	was *SettingsProvider
	// replaces is the one that ubx used until then for what this one is for.
	replaces string
}

func newSettingsPage(c *SettingsChange) (*settingsPage, error) {
	diffs, err := c.Diffs()
	if err != nil {
		return nil, err
	}
	page := &settingsPage{first: c.Before == nil}
	for _, d := range diffs {
		if !needsSetting(c, d.Setting) { // which renderOwn shows
			page.diffs = append(page.diffs, d)
		}
	}
	for _, p := range c.After.Providers {
		in := letIn{SettingsProvider: p}
		if c.Before != nil {
			for i, q := range c.Before.Providers {
				if q.RecordedName() == p.RecordedName() {
					in.was = &c.Before.Providers[i]
				} else if shortName(q.RecordedName()) == shortName(p.RecordedName()) {
					in.replaces = q.RecordedName()
				}
			}
		}
		if in.was == nil || in.was.Kind != p.Kind || in.was.Source != p.Source || in.was.Version != p.Version {
			page.letIn = append(page.letIn, in)
		}
		if p.Kind == ProviderUbx {
			page.own = append(page.own, ownProvider{p, in.was})
		}
	}
	return page, nil
}

// needsSetting is whether a setting is one of what an own provider that is there
// after c declares.
func needsSetting(c *SettingsChange, setting string) bool {
	return slices.ContainsFunc(c.After.Providers, func(p SettingsProvider) bool {
		return p.Kind == ProviderUbx && strings.HasPrefix(setting, pathSegment(pathSegment("providers", p.RecordedName()), "needs")+".")
	})
}

// takeSettings takes the settings out of doc, which is p.
func takeSettings(p *Proposal, doc map[string]interface{}) (*settingsPage, error) {
	if p.Settings == nil {
		return nil, nil
	}
	delete(doc, "settings")
	return newSettingsPage(p.Settings)
}

// renderHead says what approving is. It says nothing about when ubx uses the
// settings: the page is kept for good, and that is not the same in every
// version of ubx.
func (s *settingsPage) renderHead(r *renderBuf, stack string) {
	what := "a change of the settings of stack " + renderHeaderValue(stack) + "."
	if s.first {
		what = "the first settings of stack " + renderHeaderValue(stack) + ". The stack can't get another name after this."
	}
	r.line("This changes no infrastructure. It records " + what)
	r.line("Approving it is all there is to it: nothing has to be applied. A plan that was made before that and is not approved yet can't be approved any more.")
}

func (s *settingsPage) render(r *renderBuf) {
	if len(s.letIn) > 0 {
		r.blank()
		r.line(fmt.Sprintf("== PROVIDERS THIS LETS IN (%d) ==", len(s.letIn)))
		r.blank()
		r.line("A provider is a program. ubx downloads it and runs it, on the machine that ubx runs on and as the same user.")
		if s.letsIn(ProviderTerraform) {
			r.line("One of Terraform's gets the credentials of that machine: all of its environment, but for the secrets of the stack.")
			r.line("ubx does not download or start one of those before the approval, so it has not checked the settings that are below.")
		}
		if s.letsIn(ProviderUbx) {
			r.line("One of ubx's own gets only the variables that are named below, and those that every program needs, such as PATH and HOME.")
			r.line("To plan with one, ubx downloads its schema and starts its own program on it, to check the settings. The program gets no login for that.")
		}
		for _, p := range s.letIn {
			r.blank()
			p.render(r)
			p.renderPublisher(r)
		}
	}
	s.renderOwn(r)
	var stay []SettingDiff
	r.blank()
	r.line("== SETTINGS ==")
	if s.first {
		r.blank()
		if len(s.diffs) == 0 {
			r.line("There are none.")
		}
		for _, d := range s.diffs {
			r.line(d.Setting + " = " + renderSettingOf(d.Setting, d.After))
		}
	} else {
		for _, d := range s.diffs {
			if d.Unchanged() {
				stay = append(stay, d)
				continue
			}
			r.blank()
			r.line(d.Setting)
			r.line("  before  " + renderSettingOf(d.Setting, d.Before))
			r.line("  after   " + renderSettingOf(d.Setting, d.After))
		}
	}
	if len(stay) > 0 {
		r.blank()
		r.line("These stay as they are:")
		for _, d := range stay {
			r.line("    " + d.Setting + " = " + renderSettingOf(d.Setting, d.After))
		}
	}
	for _, d := range s.diffs {
		if d.Setting == "secrets" && d.After != nil {
			r.blank()
			r.line("A secret is only a name here. Its value is not on this page and not in the ledger.")
		}
	}
}

func (s *settingsPage) letsIn(kind string) bool {
	return slices.ContainsFunc(s.letIn, func(p letIn) bool { return p.Kind == kind })
}

// renderOwn is what each of ubx's own providers works with. All of it is in the
// settings, where a plan recorded what the schema declares.
func (s *settingsPage) renderOwn(r *renderBuf) {
	if len(s.own) == 0 {
		return
	}
	r.blank()
	r.line(fmt.Sprintf("== WHAT UBX'S OWN PROVIDERS WORK WITH (%d) ==", len(s.own)))
	r.blank()
	r.line("The schema of each one declares where it sends requests and which variables it reads. ubx starts none whose schema declares something else than this.")
	for _, p := range s.own {
		r.blank()
		r.line(renderHeaderValue(p.RecordedName()) + " " + renderHeaderValue(p.Version))
		if len(p.Config) == 0 {
			r.line("    Its settings: none.")
		} else {
			renderNames(r, "Its settings", settingsInWords(p.Config))
		}
		needs, was := p.Needs, (*ProviderNeeds)(nil)
		if needs == nil {
			needs = &ProviderNeeds{}
		}
		if len(needs.TalksTo) == 0 {
			r.line("    Its schema does not declare where it sends requests.")
		} else {
			renderNames(r, "It sends requests only to", append(hostsInWords(needs.TalksTo), "a host that one of its settings names"))
		}
		renderNames(r, "Variables that it gets, by name, without their values here", plainNames(needs.Environment))
		if len(needs.Stays) > 0 {
			renderNames(r, "Settings that can't change while the stack has resources of it", plainNames(needs.Stays))
		}
		if p.was == nil || p.was.Kind != ProviderUbx {
			continue
		}
		if was = p.was.Needs; was == nil {
			was = &ProviderNeeds{}
		}
		for _, side := range []struct {
			what string
			a, b *ProviderNeeds
		}{{"NEW since " + renderHeaderValue(p.was.Version), was, needs}, {"No longer there since " + renderHeaderValue(p.was.Version), needs, was}} {
			renderAdded(r, side.what+", hosts", hostsInWords(side.a.TalksTo), hostsInWords(side.b.TalksTo))
			renderAdded(r, side.what+", variables", plainNames(side.a.Environment), plainNames(side.b.Environment))
			renderAdded(r, side.what+", settings that can't change", plainNames(side.a.Stays), plainNames(side.b.Stays))
		}
	}
}

func renderAdded(r *renderBuf, what string, was, now []string) {
	added := slices.DeleteFunc(slices.Clone(now), func(name string) bool { return slices.Contains(was, name) })
	if len(added) > 0 {
		renderNames(r, what, added)
	}
}

// renderNames is names on the line of what, or below it if they are too long.
func renderNames(r *renderBuf, what string, names []string) {
	line := "    " + what + ": "
	switch all := strings.Join(names, ", "); {
	case len(names) == 0:
		r.line(line + "none.")
	case len(line)+len(all) <= 120:
		r.line(line + all)
	default:
		r.line(strings.TrimSuffix(line, " "))
		for _, name := range names {
			r.line("        " + name)
		}
	}
}

func plainNames(names []string) []string {
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = renderHeaderValue(name)
	}
	return out
}

func hostsInWords(hosts []string) []string {
	out := []string{}
	for _, host := range hosts {
		if domain, any := strings.CutPrefix(host, "*."); any {
			out = append(out, "every host under "+renderHeaderValue(domain))
		} else {
			out = append(out, renderHeaderValue(host))
		}
	}
	return out
}

// settingsInWords is each setting of config with its value, sorted, such as
// "region eu-central-1". A string that could be something else has quotes.
func settingsInWords(config ProviderSettings) (out []string) {
	var add func(name string, v any)
	add = func(name string, v any) {
		switch v := v.(type) {
		case map[string]any:
			if secret, ok := SecretName(v); ok {
				out = append(out, name+" from the secret "+renderHeaderValue(secret))
				return
			}
			if len(v) > 0 && !isValueMarker(v) {
				for _, k := range slices.Sorted(maps.Keys(v)) {
					add(pathSegment(name, k), v[k])
				}
				return
			}
		case string:
			if !json.Valid([]byte(v)) {
				out = append(out, name+" "+renderHeaderValue(v))
				return
			}
		}
		out = append(out, name+" "+renderValue(v))
	}
	for _, name := range slices.Sorted(maps.Keys(config)) {
		add(pathSegment("", name), config[name])
	}
	return out
}

func (p letIn) render(r *renderBuf) {
	name, version := renderHeaderValue(p.RecordedName()), renderHeaderValue(p.Version)
	head := "+ " + name + " " + version
	if p.was != nil {
		head = "~ " + name + " " + version + "  (before: " + renderHeaderValue(p.was.Version)
		if p.was.Source != p.Source || p.was.Kind != p.Kind {
			head += " of " + renderHeaderValue(p.was.Source)
		}
		head += ")"
	}
	r.line(head)
	parts := strings.Split(p.Source, "/")
	if len(parts) < 2 {
		r.line("    Its source is " + renderHeaderValue(p.Source) + ".")
		return
	}
	from, typ := renderHeaderValue(parts[len(parts)-2]), parts[len(parts)-1]
	switch p.Kind {
	case ProviderTerraform:
		r.line("    The program " + renderHeaderValue(terraformProgramName+typ) + " " + version + " from " + from + ", downloaded from " + ProviderRegistry + ".")
	case ProviderUbx:
		r.line("    The program " + DynamicProviderRepo + ", which is ubx's own. These settings do not fix its version.")
		r.line("    It works from the schema " + ubxSchemaHost + "/" + from + "/" + renderHeaderValue(ProviderSchemaRepo+typ) + " " + version + " from " + from + ".")
	default:
		r.line("    Its kind is " + renderHeaderValue(p.Kind) + ".")
	}
	if p.replaces != "" {
		r.line("    It takes the place of " + renderHeaderValue(p.replaces) + ", for the resources that were made with that one too.")
	}
}

// renderPublisher says so if ubx does not know who p is from. It knows that by
// the name alone, and has asked nobody.
func (p letIn) renderPublisher(r *renderBuf) {
	known, like := p.known()
	if known {
		return
	}
	from, name := p.publisher()
	if like != "" {
		r.line("    CAREFUL: this is not from " + like + ". The name " + renderHeaderValue(from) + " only looks like it, and is somebody else's. If you want " + renderHeaderValue(like+"/"+name) + ", decline this.")
	} else {
		r.line("    ubx does not know the publisher " + renderHeaderValue(from) + ". That is so for most of them. Make sure that this is the one you want.")
	}
	if p.Kind == ProviderUbx {
		r.line("    So this schema is not one of ubx's. It says where the program sends requests, and what it sends.")
	}
}

func renderSetting(raw []byte) string {
	if raw == nil {
		return "(not set)"
	}
	return RawText(raw)
}

// renderSettingOf is the value of a setting. A list of names that only ubx uses is the
// names.
func renderSettingOf(setting string, raw []byte) string {
	var names []string
	if (setting == "secrets" || setting == "known_dependents") && json.Unmarshal(raw, &names) == nil && len(names) > 0 {
		for i, name := range names {
			names[i] = quoteForDisplay(name)
		}
		return strings.Join(names, ", ")
	}
	return renderSetting(raw)
}

// SettingsText is what the approval page says about c, for a command that
// asks a person about it.
func SettingsText(c *SettingsChange, stack string) ([]string, error) {
	page, err := newSettingsPage(c)
	if err != nil {
		return nil, err
	}
	var r renderBuf
	page.renderHead(&r, stack)
	page.render(&r)
	return strings.Split(strings.TrimRight(r.buf.String(), "\n"), "\n"), nil
}
