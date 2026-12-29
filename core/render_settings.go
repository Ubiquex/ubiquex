package core

import (
	"fmt"
	"strings"
)

func saysSettings(version string) bool {
	switch version {
	case rendererV1, rendererV2, rendererV3, rendererV4, rendererV5, rendererV6, rendererV7, rendererV8, rendererV9, rendererV10, rendererV11, rendererV12:
		return false
	}
	return true
}

// saysSettingsAlone is that the page says "settings" for what an older one took
// from a config.
func saysSettingsAlone(version string) bool { return saysSettings(version) && version != rendererV13 }

// saysPublishers is that the page says which publishers ubx does not know.
func saysPublishers(version string) bool {
	return saysSettingsAlone(version) && version != rendererV14
}

// settingsPage is a change of settings as an approver reads it.
type settingsPage struct {
	first bool
	letIn []letIn
	diffs []SettingDiff

	publishers bool // whether to say which are not known
}

// letIn is a provider that the change adds, or takes from somewhere else or in
// another version.
type letIn struct {
	SettingsProvider
	was *SettingsProvider
	// replaces is the one that ubx used until then for what this one is for.
	replaces string
}

func newSettingsPage(c *SettingsChange, version string) (*settingsPage, error) {
	diffs, err := c.Diffs()
	if err != nil {
		return nil, err
	}
	page := &settingsPage{first: c.Before == nil, diffs: diffs, publishers: saysPublishers(version)}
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
	}
	return page, nil
}

// takeSettings takes the settings out of doc, which is p, if this version of the
// page has a layout for them.
func takeSettings(p *Proposal, doc map[string]interface{}, version string) (*settingsPage, error) {
	if p.Settings == nil || !saysSettings(version) {
		return nil, nil
	}
	delete(doc, "settings")
	return newSettingsPage(p.Settings, version)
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
		r.line("A provider is a program. ubx downloads it and runs it, on the machine that ubx runs on, and it gets the credentials of that machine.")
		r.line("ubx has not downloaded or started any of these for this page, so no provider has checked the settings below.")
		for _, p := range s.letIn {
			r.blank()
			p.render(r)
			if s.publishers {
				p.renderPublisher(r)
			}
		}
	}
	var stay []SettingDiff
	r.blank()
	r.line("== SETTINGS ==")
	if s.first {
		r.blank()
		if len(s.diffs) == 0 {
			r.line("There are none.")
		}
		for _, d := range s.diffs {
			r.line(d.Setting + " = " + renderSetting(d.After))
		}
	} else {
		for _, d := range s.diffs {
			if d.Unchanged() {
				stay = append(stay, d)
				continue
			}
			r.blank()
			r.line(d.Setting)
			r.line("  before  " + renderSetting(d.Before))
			r.line("  after   " + renderSetting(d.After))
		}
	}
	if len(stay) > 0 {
		r.blank()
		r.line("These stay as they are:")
		for _, d := range stay {
			r.line("    " + d.Setting + " = " + renderSetting(d.After))
		}
	}
	for _, d := range s.diffs {
		if d.Setting == "secrets" && d.After != nil {
			r.blank()
			r.line("A secret is only a name here. Its value is not on this page and not in the ledger.")
		}
	}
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
	return escapeNonPrintable(string(raw))
}

// SettingsText is what the approval page says about c, for a command that
// asks a person about it.
func SettingsText(c *SettingsChange, stack string) ([]string, error) {
	page, err := newSettingsPage(c, RendererVersion)
	if err != nil {
		return nil, err
	}
	var r renderBuf
	page.renderHead(&r, stack)
	page.render(&r)
	return strings.Split(strings.TrimRight(r.buf.String(), "\n"), "\n"), nil
}
