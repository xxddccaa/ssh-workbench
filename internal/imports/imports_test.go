package imports

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sshworkbench/internal/fault"
	"sshworkbench/internal/hosts"
	"sshworkbench/internal/sshconfig"
)

type memoryHostRepo struct {
	items   map[string]hosts.Profile
	order   []string
	listErr error
	putErr  error
}

func newMemoryHostRepo() *memoryHostRepo {
	return &memoryHostRepo{items: make(map[string]hosts.Profile)}
}

func (r *memoryHostRepo) ListHosts(context.Context) ([]hosts.Profile, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	out := make([]hosts.Profile, 0, len(r.order))
	for _, id := range r.order {
		if item, ok := r.items[id]; ok {
			out = append(out, item)
		}
	}
	return out, nil
}

func (r *memoryHostRepo) GetHost(_ context.Context, id string) (hosts.Profile, error) {
	item, ok := r.items[id]
	if !ok {
		return hosts.Profile{}, fault.New(404, "host_not_found", "主机不存在。")
	}
	return item, nil
}

func (r *memoryHostRepo) PutHost(_ context.Context, profile hosts.Profile) error {
	if r.putErr != nil {
		return r.putErr
	}
	if _, exists := r.items[profile.ID]; !exists {
		r.order = append(r.order, profile.ID)
	}
	r.items[profile.ID] = profile
	return nil
}

func (r *memoryHostRepo) DeleteHost(_ context.Context, id string) error {
	delete(r.items, id)
	return nil
}

func faultCode(err error) string {
	var problem *fault.Error
	if errors.As(err, &problem) {
		return problem.Code
	}
	return ""
}

func candidateByAlias(t *testing.T, preview Preview, alias string) Candidate {
	t.Helper()
	for _, c := range preview.Candidates {
		if c.Alias == alias {
			return c
		}
	}
	t.Fatalf("candidate %q not found in %+v", alias, preview.Candidates)
	return Candidate{}
}

func writeLocalSSHConfig(t *testing.T, content string) string {
	t.Helper()
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

func TestPreviewTextParsingAndDuplicates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("multi-host wildcards directives and existing detection", func(t *testing.T) {
		t.Parallel()
		repo := newMemoryHostRepo()
		hostSvc := hosts.New(repo)
		if _, err := hostSvc.Save(ctx, "", hosts.Profile{
			Name:     "already-named",
			Hostname: "named.internal",
			Port:     22,
			Username: "ops",
			AuthMode: hosts.AuthPassword,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := hostSvc.Save(ctx, "", hosts.Profile{
			Name:     "existing-by-addr",
			Hostname: "Web.Prod.Example",
			Port:     2222,
			Username: "deploy",
			AuthMode: hosts.AuthPassword,
		}); err != nil {
			t.Fatal(err)
		}

		cfg := `
Host *.prod
    Port 2222
    User deploy
    ForwardAgent yes

Host app.prod
    HostName web.prod.example
    IdentityFile ~/.ssh/prod_ed25519
    ProxyJump bastion,ops@hop2.example:2202

Host proxyhost
    HostName proxy.example
    ProxyCommand ssh -W %h:%p gateway

Host already-named
    HostName other.internal
    User other

Host broken-port
    HostName bad.example
    Port notaport

Host blocked-local
    HostName lc.example
    LocalCommand echo hi

Host *
    User defaultuser
    Port 2200
`
		svc := New(hostSvc, true, true)
		preview, err := svc.Preview(ctx, Source{Local: false, Content: []byte(cfg)})
		if err != nil {
			t.Fatalf("preview failed: %v", err)
		}
		if preview.Diagnostics == nil {
			t.Fatal("expected non-nil Diagnostics slice")
		}
		if len(preview.Candidates) != 5 {
			t.Fatalf("expected 5 concrete hosts (wildcards excluded), got %d: %+v", len(preview.Candidates), preview.Candidates)
		}

		app := candidateByAlias(t, preview, "app.prod")
		if app.Hostname != "web.prod.example" || app.Port != 2222 || app.User != "deploy" {
			t.Fatalf("unexpected app fields: %+v", app)
		}
		if !app.Existing {
			t.Fatalf("expected app.prod to match existing host case-insensitively: %+v", app)
		}
		if len(app.IdentityFiles) != 1 || app.IdentityFiles[0] != "~/.ssh/prod_ed25519" {
			t.Fatalf("unexpected identity files: %+v", app.IdentityFiles)
		}
		if len(app.Jumps) != 2 || app.Jumps[0].Hostname != "bastion" || app.Jumps[1].User != "ops" || app.Jumps[1].Port != 2202 {
			t.Fatalf("unexpected jumps: %+v", app.Jumps)
		}
		hasForwardAgentWarn := false
		for _, d := range app.Diagnostics {
			if d.Directive == "ForwardAgent" && d.Level == sshconfig.LevelWarning {
				hasForwardAgentWarn = true
			}
		}
		if !hasForwardAgentWarn {
			t.Fatalf("expected ForwardAgent warning diagnostic, got %+v", app.Diagnostics)
		}

		ph := candidateByAlias(t, preview, "proxyhost")
		if ph.ProxyCommand != "ssh -W %h:%p gateway" || ph.Port != 2200 || ph.User != "defaultuser" || ph.Existing {
			t.Fatalf("unexpected proxyhost: %+v", ph)
		}

		named := candidateByAlias(t, preview, "already-named")
		if !named.Existing {
			t.Fatalf("expected already-named existing=true: %+v", named)
		}

		broken := candidateByAlias(t, preview, "broken-port")
		if broken.Importable {
			t.Fatalf("expected broken-port importable=false: %+v", broken)
		}

		blocked := candidateByAlias(t, preview, "blocked-local")
		foundBlocked := false
		for _, d := range blocked.Diagnostics {
			if d.Level == sshconfig.LevelBlocked && d.Directive == "LocalCommand" {
				foundBlocked = true
			}
		}
		if !foundBlocked {
			t.Fatalf("expected LocalCommand blocked diagnostic, got %+v", blocked.Diagnostics)
		}
	})

	t.Run("oversized and long-line configs return invalid_ssh_config", func(t *testing.T) {
		t.Parallel()
		svc := New(hosts.New(newMemoryHostRepo()), true, true)
		tooBig := make([]byte, sshconfig.MaxConfigSize+1)
		if _, err := svc.Preview(ctx, Source{Content: tooBig}); faultCode(err) != "invalid_ssh_config" {
			t.Fatalf("expected invalid_ssh_config for oversized text, got %v", err)
		}
		longLine := []byte("Host web\n    HostName " + strings.Repeat("a", 9*1024) + "\n")
		if _, err := svc.Preview(ctx, Source{Content: longLine}); faultCode(err) != "invalid_ssh_config" {
			t.Fatalf("expected invalid_ssh_config for oversized line, got %v", err)
		}
	})

	t.Run("hosts list error propagates", func(t *testing.T) {
		t.Parallel()
		sentinel := errors.New("db down")
		repo := newMemoryHostRepo()
		repo.listErr = sentinel
		svc := New(hosts.New(repo), true, true)
		if _, err := svc.Preview(ctx, Source{Content: []byte("Host a\n    HostName a.test\n")}); !errors.Is(err, sentinel) {
			t.Fatalf("expected %v, got %v", sentinel, err)
		}
	})
}

func TestApplyValidationAndSelection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := New(hosts.New(newMemoryHostRepo()), true, true)

	tooMany := make([]string, 501)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("h%d", i)
	}
	cases := []struct {
		name     string
		source   Source
		aliases  []string
		group    string
		wantCode string
	}{
		{
			name:     "empty selection",
			source:   Source{Content: []byte("Host a\n")},
			aliases:  nil,
			wantCode: "invalid_import_selection",
		},
		{
			name:     "over 500 selected",
			source:   Source{Content: []byte("Host a\n")},
			aliases:  tooMany,
			wantCode: "invalid_import_selection",
		},
		{
			name:     "group over 80 runes",
			source:   Source{Content: []byte("Host a\n")},
			aliases:  []string{"a"},
			group:    strings.Repeat("组", 81),
			wantCode: "invalid_group",
		},
		{
			name:     "invalid config source",
			source:   Source{Content: make([]byte, sshconfig.MaxConfigSize+1)},
			aliases:  []string{"a"},
			wantCode: "invalid_ssh_config",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := svc.Apply(ctx, tc.source, tc.aliases, tc.group); faultCode(err) != tc.wantCode {
				t.Fatalf("got code %q (%v), want %q", faultCode(err), err, tc.wantCode)
			}
		})
	}
}

func TestApplyBehaviorJumpsAuthAndSkips(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("default group dedup skips and long alias truncation", func(t *testing.T) {
		t.Parallel()
		repo := newMemoryHostRepo()
		hostSvc := hosts.New(repo)
		if _, err := hostSvc.Save(ctx, "", hosts.Profile{
			Name:     "dup-host",
			Hostname: "dup.internal",
			Port:     22,
			Username: "ops",
			AuthMode: hosts.AuthPassword,
		}); err != nil {
			t.Fatal(err)
		}
		longAlias := strings.Repeat("长", 95)
		cfg := fmt.Sprintf(`
Host web
    HostName web.internal
    User ops

Host dup-host
    HostName dup.internal
    User ops

Host no-user
    HostName nouser.internal

Host bad-port
    HostName bad.internal
    Port 99999

Host too-deep
    HostName deep.internal
    User ops
    ProxyJump a@h1.test,a@h2.test,a@h3.test,a@h4.test,a@h5.test

Host %s
    HostName long.internal
    User ops
`, longAlias)
		svc := New(hostSvc, true, true)
		res, err := svc.Apply(ctx, Source{Content: []byte(cfg)}, []string{"web", "web", "missing", "dup-host", "no-user", "bad-port", "too-deep", longAlias}, "   ")
		if err != nil {
			t.Fatalf("apply failed: %v", err)
		}
		if len(res.Created) != 2 {
			t.Fatalf("expected 2 created (web deduped + long alias), got %+v", res.Created)
		}
		if res.Created[0].Group != "SSH 配置导入" {
			t.Fatalf("expected default group, got %q", res.Created[0].Group)
		}
		if len([]rune(res.Created[1].Name)) != 80 {
			t.Fatalf("expected truncated 80-rune name, got %d runes", len([]rune(res.Created[1].Name)))
		}
		if len(res.Skipped) != 5 {
			t.Fatalf("expected 5 skipped entries, got %+v", res.Skipped)
		}
		skipped := make(map[string]string, len(res.Skipped))
		for _, s := range res.Skipped {
			skipped[s.Alias] = s.Reason
		}
		for _, alias := range []string{"missing", "dup-host", "no-user", "bad-port", "too-deep"} {
			if _, ok := skipped[alias]; !ok {
				t.Fatalf("expected %q in skipped: %+v", alias, skipped)
			}
		}
	})

	t.Run("alias jump recursive import and reuse existing jump", func(t *testing.T) {
		t.Parallel()
		repo := newMemoryHostRepo()
		hostSvc := hosts.New(repo)
		existingJump, err := hostSvc.Save(ctx, "", hosts.Profile{
			Name:     "preexisting-bastion",
			Hostname: "pre.internal",
			Port:     22,
			Username: "jump",
			AuthMode: hosts.AuthPassword,
		})
		if err != nil {
			t.Fatal(err)
		}
		cfg := `
Host bastion
    HostName bastion.internal
    User jump

Host target-new-jump
    HostName target1.internal
    User app
    ProxyJump bastion

Host preexisting-bastion
    HostName pre.internal
    User jump

Host target-existing-jump
    HostName target2.internal
    User app
    ProxyJump preexisting-bastion
`
		svc := New(hostSvc, true, true)
		res, err := svc.Apply(ctx, Source{Content: []byte(cfg)}, []string{"target-new-jump", "target-existing-jump"}, "prod")
		if err != nil {
			t.Fatalf("apply failed: %v", err)
		}
		if len(res.Skipped) != 0 {
			t.Fatalf("expected no skips, got %+v", res.Skipped)
		}
		if len(res.Created) != 3 {
			t.Fatalf("expected 3 created (bastion, target1, target2), got %+v", res.Created)
		}
		if res.Created[0].Name != "bastion" || res.Created[1].JumpHostID != res.Created[0].ID {
			t.Fatalf("expected target1 linked to newly imported bastion, got %+v", res.Created)
		}
		if res.Created[2].Name != "target-existing-jump" || res.Created[2].JumpHostID != existingJump.ID {
			t.Fatalf("expected target2 linked to existing jump %q, got %+v", existingJump.ID, res.Created[2])
		}
	})

	t.Run("inline jump creation and chaining respects allowAgent", func(t *testing.T) {
		t.Parallel()
		cfg := `
Host leaf
    HostName leaf.internal
    User app
    ProxyJump hop1@h1.internal:2201,hop2@h2.internal:2202

Host leaf2
    HostName leaf2.internal
    User app
    ProxyJump hop1@h1.internal:2201
`
		for _, allowAgent := range []bool{true, false} {
			t.Run(fmt.Sprintf("allowAgent=%v", allowAgent), func(t *testing.T) {
				t.Parallel()
				hostSvc := hosts.New(newMemoryHostRepo())
				res, err := New(hostSvc, allowAgent, true).Apply(ctx, Source{Content: []byte(cfg)}, []string{"leaf", "leaf2"}, "net")
				if err != nil {
					t.Fatalf("apply failed: %v", err)
				}
				if len(res.Skipped) != 0 {
					t.Fatalf("unexpected skips: %+v", res.Skipped)
				}
				// hop1, hop2, leaf, leaf2 (hop1 reused for leaf2)
				if len(res.Created) != 4 {
					t.Fatalf("expected 4 created hosts, got %+v", res.Created)
				}
				wantJumpAuth := hosts.AuthPassword
				if allowAgent {
					wantJumpAuth = hosts.AuthAgent
				}
				hop1, hop2, leaf, leaf2 := res.Created[0], res.Created[1], res.Created[2], res.Created[3]
				if hop1.AuthMode != wantJumpAuth || hop1.Color != "amber" || hop2.JumpHostID != hop1.ID || leaf.JumpHostID != hop2.ID {
					t.Fatalf("unexpected inline jump chain: %+v", res.Created)
				}
				if leaf2.JumpHostID != hop1.ID {
					t.Fatalf("expected leaf2 to reuse hop1 (%s), got %s", hop1.ID, leaf2.JumpHostID)
				}
			})
		}
	})

	t.Run("auth mode selection with allowAgent and identity files", func(t *testing.T) {
		t.Parallel()
		cfg := `
Host agent-host
    HostName a.internal
    User ops

Host key-only-host
    HostName k.internal
    User ops
    IdentityFile ~/.ssh/id_ed25519
    IdentitiesOnly yes

Host key-or-agent
    HostName ka.internal
    User ops
    IdentityFile ~/.ssh/id_ed25519
`
		for _, tc := range []struct {
			allowAgent bool
			want       map[string]string
		}{
			{
				allowAgent: true,
				want: map[string]string{
					"agent-host":    hosts.AuthAgent,
					"key-only-host": hosts.AuthKey,
					"key-or-agent":  hosts.AuthAgent,
				},
			},
			{
				allowAgent: false,
				want: map[string]string{
					"agent-host":    hosts.AuthPassword,
					"key-only-host": hosts.AuthKey,
					"key-or-agent":  hosts.AuthKey,
				},
			},
		} {
			hostSvc := hosts.New(newMemoryHostRepo())
			res, err := New(hostSvc, tc.allowAgent, true).Apply(ctx, Source{Content: []byte(cfg)}, []string{"agent-host", "key-only-host", "key-or-agent"}, "auth")
			if err != nil {
				t.Fatalf("apply failed: %v", err)
			}
			for _, profile := range res.Created {
				if profile.AuthMode != tc.want[profile.Name] {
					t.Fatalf("allowAgent=%v host=%s got auth=%q want %q", tc.allowAgent, profile.Name, profile.AuthMode, tc.want[profile.Name])
				}
			}
		}
	})

	t.Run("repo errors skip cleanly", func(t *testing.T) {
		t.Parallel()
		cfg := "Host app\n    HostName app.internal\n    User ops\n"

		listErrRepo := newMemoryHostRepo()
		listErrRepo.listErr = errors.New("list failed")
		res, err := New(hosts.New(listErrRepo), true, true).Apply(ctx, Source{Content: []byte(cfg)}, []string{"app"}, "g")
		if err != nil || len(res.Skipped) != 1 || res.Skipped[0].Reason != "无法读取已有主机。" {
			t.Fatalf("expected skip on list error, got res=%+v err=%v", res, err)
		}

		putErrRepo := newMemoryHostRepo()
		putErrRepo.putErr = fault.New(500, "save_failed", "保存失败")
		res, err = New(hosts.New(putErrRepo), true, true).Apply(ctx, Source{Content: []byte(cfg)}, []string{"app"}, "g")
		if err != nil || len(res.Skipped) != 1 || res.Skipped[0].Reason != "保存失败" {
			t.Fatalf("expected skip on put error, got res=%+v err=%v", res, err)
		}
	})
}

func TestLocalSSHConfigListResolveAndApply(t *testing.T) {
	// Uses t.Setenv("HOME"/"USERPROFILE", ...); never call t.Parallel().
	ctx := context.Background()

	t.Run("missing local config returns empty list", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		svc := New(hosts.New(newMemoryHostRepo()), true, true)
		list, err := svc.ListHosts()
		if err != nil {
			t.Fatalf("list failed: %v", err)
		}
		if len(list.Hosts) != 0 || list.Diagnostics == nil {
			t.Fatalf("expected empty hosts and non-nil diagnostics, got %+v", list)
		}
	})

	t.Run("directory config returns invalid_ssh_config", func(t *testing.T) {
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, ".ssh", "config"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		svc := New(hosts.New(newMemoryHostRepo()), true, true)
		if _, err := svc.ListHosts(); faultCode(err) != "invalid_ssh_config" {
			t.Fatalf("expected invalid_ssh_config, got %v", err)
		}
	})

	t.Run("ListHosts ResolveHost and local Apply", func(t *testing.T) {
		externalDir := t.TempDir()
		externalKey := filepath.Join(externalDir, "ext_key")
		cfg := fmt.Sprintf(`
Host bastion
    HostName bastion.internal
    User bastionuser
    Port 2200
    IdentityFile ~/.ssh/bastion_key

Host app
    HostName app.internal
    User appuser
    IdentityFile ~/.ssh/app_ed25519
    IdentitiesOnly yes
    ProxyJump override@bastion:2222,inline.jump.internal

Host ext-key-host
    HostName ext.internal
    IdentityFile %s

Host no-user-local
    HostName local.internal
    ProxyCommand ssh -W %%h:%%p gw
`, externalKey)
		writeLocalSSHConfig(t, cfg)

		hostSvc := hosts.New(newMemoryHostRepo())
		svc := New(hostSvc, false, true)

		list, err := svc.ListHosts()
		if err != nil {
			t.Fatalf("ListHosts failed: %v", err)
		}
		if len(list.Hosts) != 4 {
			t.Fatalf("expected 4 hosts, got %+v", list.Hosts)
		}
		byID := make(map[string]SSHConfigHost, len(list.Hosts))
		for _, h := range list.Hosts {
			byID[h.ID] = h
			if h.Diagnostics == nil {
				t.Fatalf("expected non-nil Diagnostics on %s", h.ID)
			}
		}
		if byID["sshcfg:app"].ID != "sshcfg:app" || !byID["sshcfg:app"].IdentitiesOnly {
			t.Fatalf("unexpected app host entry: %+v", byID["sshcfg:app"])
		}
		if byID["sshcfg:no-user-local"].User == "" || byID["sshcfg:no-user-local"].ProxyCommand != "ssh -W %h:%p gw" {
			t.Fatalf("expected fallback username and proxyCommand: %+v", byID["sshcfg:no-user-local"])
		}

		// Missing alias returns 404.
		if _, _, err := svc.ResolveHost("does-not-exist"); faultCode(err) != "ssh_config_host_not_found" {
			t.Fatalf("expected ssh_config_host_not_found, got %v", err)
		}

		// Multi-hop resolve: alias override + inline fallback.
		profile, jumps, err := svc.ResolveHost("app")
		if err != nil {
			t.Fatalf("ResolveHost failed: %v", err)
		}
		if profile.ID != "sshcfg:app" || profile.AuthMode != hosts.AuthAuto || profile.Username != "appuser" {
			t.Fatalf("unexpected target profile: %+v", profile)
		}
		if len(jumps) != 2 {
			t.Fatalf("expected 2 jumps, got %+v", jumps)
		}
		if jumps[0].ID != "sshcfg:bastion" || jumps[0].Username != "override" || jumps[0].Port != 2222 {
			t.Fatalf("expected overridden alias jump, got %+v", jumps[0])
		}
		if jumps[1].ID != "sshcfg-jump:inline.jump.internal" || jumps[1].Username != "appuser" || jumps[1].Port != 22 || jumps[1].Color != "amber" {
			t.Fatalf("expected inline fallback jump, got %+v", jumps[1])
		}

		// Local Preview marks none existing before import.
		preview, err := svc.Preview(ctx, Source{Local: true})
		if err != nil {
			t.Fatalf("local preview failed: %v", err)
		}
		if candidateByAlias(t, preview, "app").Existing {
			t.Fatal("expected app not existing before apply")
		}

		// Local Apply uses AuthAuto, ~/... relative IdentityFile, external absolute key, and OS user fallback.
		res, err := svc.Apply(ctx, Source{Local: true}, []string{"app", "ext-key-host", "no-user-local"}, "local")
		if err != nil {
			t.Fatalf("local apply failed: %v", err)
		}
		if len(res.Skipped) != 0 {
			t.Fatalf("unexpected skips: %+v", res.Skipped)
		}
		created := make(map[string]hosts.Profile, len(res.Created))
		for _, p := range res.Created {
			created[p.Name] = p
		}
		if created["app"].AuthMode != hosts.AuthAuto || created["app"].IdentityFile != "~/.ssh/app_ed25519" {
			t.Fatalf("expected AuthAuto with ~/.ssh/app_ed25519, got %+v", created["app"])
		}
		if created["ext-key-host"].AuthMode != hosts.AuthAuto || created["ext-key-host"].IdentityFile != externalKey {
			t.Fatalf("expected external absolute key %q, got %+v", externalKey, created["ext-key-host"])
		}
		if created["no-user-local"].Username == "" || created["no-user-local"].AuthMode != hosts.AuthAuto {
			t.Fatalf("expected local username fallback and AuthAuto, got %+v", created["no-user-local"])
		}
	})
}

func TestImportRemoteDisablesProxyCommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := `
Host proxy-direct
    HostName proxy.internal
    User ops
    ProxyCommand ssh -W %h:%p gateway

Host bastion-proxy
    HostName bastion.internal
    User jump
    ProxyCommand nc %h %p

Host via-proxy-jump
    HostName target.internal
    User app
    ProxyJump bastion-proxy

Host clean
    HostName clean.internal
    User ops
`
	t.Run("localFiles false blocks ProxyCommand in preview and apply including jump aliases", func(t *testing.T) {
		t.Parallel()
		hostSvc := hosts.New(newMemoryHostRepo())
		svc := New(hostSvc, false, false)

		preview, err := svc.Preview(ctx, Source{Local: false, Content: []byte(cfg)})
		if err != nil {
			t.Fatalf("preview failed: %v", err)
		}
		for _, alias := range []string{"proxy-direct", "bastion-proxy"} {
			c := candidateByAlias(t, preview, alias)
			if c.ProxyCommand != "" {
				t.Fatalf("expected ProxyCommand stripped for %s, got %q", alias, c.ProxyCommand)
			}
			if c.Importable {
				t.Fatalf("expected %s not importable when localFiles=false: %+v", alias, c)
			}
			found := false
			for _, d := range c.Diagnostics {
				if d.Level == sshconfig.LevelBlocked && d.Directive == "ProxyCommand" && d.Message == proxyCommandDisabledMessage {
					found = true
				}
			}
			if !found {
				t.Fatalf("expected blocked ProxyCommand diagnostic on %s, got %+v", alias, c.Diagnostics)
			}
		}
		clean := candidateByAlias(t, preview, "clean")
		if !clean.Importable || clean.ProxyCommand != "" {
			t.Fatalf("expected clean candidate unaffected: %+v", clean)
		}

		res, err := svc.Apply(ctx, Source{Local: false, Content: []byte(cfg)}, []string{"proxy-direct", "bastion-proxy", "via-proxy-jump", "clean"}, "remote")
		if err != nil {
			t.Fatalf("apply failed: %v", err)
		}
		if len(res.Created) != 1 || res.Created[0].Name != "clean" || res.Created[0].ProxyCommand != "" {
			t.Fatalf("expected only clean host created, got %+v", res.Created)
		}
		skipped := make(map[string]string, len(res.Skipped))
		for _, s := range res.Skipped {
			skipped[s.Alias] = s.Reason
		}
		if skipped["proxy-direct"] != proxyCommandDisabledMessage {
			t.Fatalf("expected proxy-direct skip reason %q, got %+v", proxyCommandDisabledMessage, skipped)
		}
		if skipped["bastion-proxy"] != proxyCommandDisabledMessage {
			t.Fatalf("expected bastion-proxy skip reason %q, got %+v", proxyCommandDisabledMessage, skipped)
		}
		if _, ok := skipped["via-proxy-jump"]; !ok {
			t.Fatalf("expected via-proxy-jump skipped when jump uses ProxyCommand, got %+v", skipped)
		}
		stored, err := hostSvc.List(ctx)
		if err != nil {
			t.Fatalf("list hosts failed: %v", err)
		}
		if len(stored) != 1 || stored[0].Name != "clean" {
			t.Fatalf("expected only clean host persisted, got %+v", stored)
		}

		// Also verify recursive asJump=true import refuses ProxyCommand candidates
		// even if sshconfig passed the parent through.
		run := &application{
			service: svc,
			ctx:     ctx,
			group:   "remote",
			candidates: map[string]sshconfig.Candidate{
				"jump-with-proxy": {
					Alias:        "jump-with-proxy",
					Hostname:     "jump.internal",
					Port:         22,
					User:         "jump",
					ProxyCommand: "nc %h %p",
					Importable:   true,
				},
			},
			created: map[string]string{},
			result:  Result{Created: []hosts.Profile{}, Skipped: []Skip{}},
		}
		if gotID := run.importAlias("jump-with-proxy", true); gotID != "" {
			t.Fatalf("expected asJump=true ProxyCommand candidate rejected, got id %q", gotID)
		}
		if len(run.result.Created) != 0 || len(run.result.Skipped) != 1 || run.result.Skipped[0].Reason != proxyCommandDisabledMessage {
			t.Fatalf("unexpected asJump=true result: %+v", run.result)
		}
	})

	t.Run("localFiles true retains ProxyCommand import", func(t *testing.T) {
		t.Parallel()
		hostSvc := hosts.New(newMemoryHostRepo())
		svc := New(hostSvc, true, true)

		preview, err := svc.Preview(ctx, Source{Local: false, Content: []byte(cfg)})
		if err != nil {
			t.Fatalf("preview failed: %v", err)
		}
		direct := candidateByAlias(t, preview, "proxy-direct")
		if !direct.Importable || direct.ProxyCommand != "ssh -W %h:%p gateway" {
			t.Fatalf("expected localFiles=true to retain ProxyCommand, got %+v", direct)
		}
		res, err := svc.Apply(ctx, Source{Local: false, Content: []byte(cfg)}, []string{"proxy-direct"}, "local")
		if err != nil {
			t.Fatalf("apply failed: %v", err)
		}
		if len(res.Skipped) != 0 || len(res.Created) != 1 || res.Created[0].ProxyCommand != "ssh -W %h:%p gateway" {
			t.Fatalf("expected proxy-direct imported intact, got %+v", res)
		}
	})

	t.Run("localFiles false defense in depth strips non-empty ProxyCommand on direct save", func(t *testing.T) {
		t.Parallel()
		hostSvc := hosts.New(newMemoryHostRepo())
		svc := New(hostSvc, false, false)
		// Whitespace-only ProxyCommand is not treated as an executable proxy command
		// and must still never be persisted as non-empty when localFiles=false.
		whitespaceCfg := "Host blank\n    HostName blank.internal\n    User ops\n    ProxyCommand \"   \"\n"
		res, err := svc.Apply(ctx, Source{Local: false, Content: []byte(whitespaceCfg)}, []string{"blank"}, "remote")
		if err != nil {
			t.Fatalf("apply failed: %v", err)
		}
		for _, created := range res.Created {
			if created.ProxyCommand != "" {
				t.Fatalf("expected empty ProxyCommand persisted when localFiles=false, got %q", created.ProxyCommand)
			}
		}
	})
}
