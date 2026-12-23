package workspaces

import (
	"testing"
	"time"
)

func TestWorkspaceValidation(test *testing.T) {
	valid := Default()
	valid.Layout = Layout{Split: "grid", Tabs: []Tab{{HostID: "a"}}, Sizes: []float64{40, 60}}
	valid.Preferences.Keybindings = map[string]string{"tab.next": "Alt+Shift+ArrowRight", "files.toggle": ""}
	valid.Projects = []Project{{HostID: "a", Path: "/workspace/app", Name: "app", Pinned: true, LastUsedAt: time.Now().UTC()}}
	valid.Forwards = []SavedForward{{HostID: "a", RemotePort: 8125, LastUsedAt: time.Now().UTC()}}
	if err := Validate(valid); err != nil {
		test.Fatal(err)
	}
	for name, mutate := range map[string]func(*Workspace){
		"unknown split":   func(workspace *Workspace) { workspace.Layout.Split = "mosaic" },
		"too many tabs":   func(workspace *Workspace) { workspace.Layout.Tabs = make([]Tab, 33) },
		"empty host":      func(workspace *Workspace) { workspace.Layout.Tabs = []Tab{{}} },
		"tiny pane":       func(workspace *Workspace) { workspace.Layout.Sizes = []float64{1, 99} },
		"font":            func(workspace *Workspace) { workspace.Preferences.FontSize = 72 },
		"scrollback":      func(workspace *Workspace) { workspace.Preferences.Scrollback = 10 },
		"cursor":          func(workspace *Workspace) { workspace.Preferences.CursorStyle = "beam" },
		"unknown action":  func(workspace *Workspace) { workspace.Preferences.Keybindings = map[string]string{"rm": "Alt+KeyR"} },
		"malformed combo": func(workspace *Workspace) { workspace.Preferences.Keybindings = map[string]string{"tab.next": "<script>"} },
		"relative project": func(workspace *Workspace) {
			workspace.Projects = []Project{{HostID: "a", Path: "relative/dir"}}
		},
		"project newline": func(workspace *Workspace) {
			workspace.Projects = []Project{{HostID: "a", Path: "/tmp/bad\npath"}}
		},
		"project escape": func(workspace *Workspace) {
			workspace.Projects = []Project{{HostID: "a", Path: "/tmp/bad\x1bpath"}}
		},
		"project empty host": func(workspace *Workspace) {
			workspace.Projects = []Project{{HostID: "", Path: "/tmp/ok"}}
		},
		"project long name": func(workspace *Workspace) {
			name := ""
			for range 81 {
				name += "项"
			}
			workspace.Projects = []Project{{HostID: "a", Path: "/tmp/ok", Name: name}}
		},
		"too many projects": func(workspace *Workspace) {
			workspace.Projects = make([]Project, 201)
		},
		"forward empty host": func(workspace *Workspace) {
			workspace.Forwards = []SavedForward{{HostID: "", RemotePort: 3000}}
		},
		"forward bad port": func(workspace *Workspace) {
			workspace.Forwards = []SavedForward{{HostID: "a", RemotePort: 65536}}
		},
		"too many forwards": func(workspace *Workspace) {
			workspace.Forwards = make([]SavedForward, 201)
		},
	} {
		candidate := valid
		candidate.Layout.Tabs = append([]Tab(nil), valid.Layout.Tabs...)
		candidate.Preferences.Keybindings = map[string]string{}
		candidate.Projects = append([]Project(nil), valid.Projects...)
		candidate.Forwards = append([]SavedForward(nil), valid.Forwards...)
		mutate(&candidate)
		if Validate(candidate) == nil {
			test.Errorf("%s accepted", name)
		}
	}
}
