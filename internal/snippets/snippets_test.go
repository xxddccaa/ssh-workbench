package snippets

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"sshworkbench/internal/fault"
)

type memoryRepository struct {
	items     map[string]Snippet
	order     []string
	listErr   error
	getErr    error
	putErr    error
	deleteErr error
	putCalls  int
}

func newMemoryRepository() *memoryRepository {
	return &memoryRepository{items: make(map[string]Snippet)}
}

func (r *memoryRepository) ListSnippets(context.Context) ([]Snippet, error) {
	if r.listErr != nil {
		return nil, r.listErr
	}
	out := make([]Snippet, 0, len(r.order))
	for _, id := range r.order {
		if item, ok := r.items[id]; ok {
			out = append(out, item)
		}
	}
	return out, nil
}

func (r *memoryRepository) GetSnippet(_ context.Context, id string) (Snippet, error) {
	if r.getErr != nil {
		return Snippet{}, r.getErr
	}
	item, ok := r.items[id]
	if !ok {
		return Snippet{}, fault.New(404, "snippet_not_found", "命令片段不存在。")
	}
	return item, nil
}

func (r *memoryRepository) PutSnippet(_ context.Context, item Snippet) error {
	r.putCalls++
	if r.putErr != nil {
		return r.putErr
	}
	if _, exists := r.items[item.ID]; !exists {
		r.order = append(r.order, item.ID)
	}
	r.items[item.ID] = item
	return nil
}

func (r *memoryRepository) DeleteSnippet(_ context.Context, id string) error {
	if r.deleteErr != nil {
		return r.deleteErr
	}
	if _, ok := r.items[id]; !ok {
		return fault.New(404, "snippet_not_found", "命令片段不存在。")
	}
	delete(r.items, id)
	return nil
}

func (r *memoryRepository) seedCount(n int) {
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("snip-%03d", i)
		r.items[id] = Snippet{ID: id, Name: id, Command: "echo ok"}
		r.order = append(r.order, id)
	}
}

func faultCode(err error) string {
	var problem *fault.Error
	if errors.As(err, &problem) {
		return problem.Code
	}
	return ""
}

func TestValidateTable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		snippet  Snippet
		wantCode string
	}{
		{
			name:     "empty name",
			snippet:  Snippet{Name: "", Command: "ls"},
			wantCode: "invalid_snippet_name",
		},
		{
			name:     "name over 80 runes",
			snippet:  Snippet{Name: strings.Repeat("命", 81), Command: "ls"},
			wantCode: "invalid_snippet_name",
		},
		{
			name:     "name contains cr",
			snippet:  Snippet{Name: "a\rb", Command: "ls"},
			wantCode: "invalid_snippet_name",
		},
		{
			name:     "name contains lf",
			snippet:  Snippet{Name: "a\nb", Command: "ls"},
			wantCode: "invalid_snippet_name",
		},
		{
			name:     "name contains null",
			snippet:  Snippet{Name: "a\x00b", Command: "ls"},
			wantCode: "invalid_snippet_name",
		},
		{
			name:     "name invalid utf8",
			snippet:  Snippet{Name: string([]byte{0xff}), Command: "ls"},
			wantCode: "invalid_snippet_name",
		},
		{
			name:     "empty command",
			snippet:  Snippet{Name: "ok", Command: ""},
			wantCode: "invalid_snippet_command",
		},
		{
			name:     "whitespace only command",
			snippet:  Snippet{Name: "ok", Command: "   \t\n  "},
			wantCode: "invalid_snippet_command",
		},
		{
			name:     "command exceeds 16 KiB",
			snippet:  Snippet{Name: "ok", Command: strings.Repeat("x", commandLimit+1)},
			wantCode: "invalid_snippet_command",
		},
		{
			name:     "command contains null",
			snippet:  Snippet{Name: "ok", Command: "echo\x00hi"},
			wantCode: "invalid_snippet_command",
		},
		{
			name:     "command invalid utf8",
			snippet:  Snippet{Name: "ok", Command: string([]byte{0xfe, 0xff})},
			wantCode: "invalid_snippet_command",
		},
		{
			name:     "description over 200 runes",
			snippet:  Snippet{Name: "ok", Command: "ls", Description: strings.Repeat("说", 201)},
			wantCode: "invalid_snippet_description",
		},
		{
			name:     "description invalid utf8",
			snippet:  Snippet{Name: "ok", Command: "ls", Description: string([]byte{0x80})},
			wantCode: "invalid_snippet_description",
		},
		{
			name:    "valid boundary values",
			snippet: Snippet{Name: strings.Repeat("命", 80), Command: strings.Repeat("x", commandLimit), Description: strings.Repeat("说", 200)},
		},
		{
			name:    "valid multiline command with leading indentation",
			snippet: Snippet{Name: "indent", Command: "  if true; then\n    echo hi\n  fi"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := Validate(tc.snippet)
			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if got := faultCode(err); got != tc.wantCode {
				t.Fatalf("got code %q (%v), want %q", got, err, tc.wantCode)
			}
		})
	}
}

func TestSaveCreateUpdateTrimAndLimit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("whitespace-only name rejected after trim", func(t *testing.T) {
		t.Parallel()
		repo := newMemoryRepository()
		svc := New(repo)
		if _, err := svc.Save(ctx, "", Snippet{Name: "  \t  ", Command: "ls"}); faultCode(err) != "invalid_snippet_name" {
			t.Fatalf("expected invalid_snippet_name, got %v", err)
		}
		if repo.putCalls != 0 {
			t.Fatalf("expected no PutSnippet call, got %d", repo.putCalls)
		}
	})

	t.Run("create trims name and description and preserves leading command indent", func(t *testing.T) {
		t.Parallel()
		repo := newMemoryRepository()
		svc := New(repo)
		saved, err := svc.Save(ctx, "", Snippet{
			Name:        "  deploy script  ",
			Command:     "  echo hello\r\n  ls -la\r\n\r\n",
			Description: "  run on web  ",
		})
		if err != nil {
			t.Fatalf("save failed: %v", err)
		}
		if saved.ID == "" {
			t.Fatal("expected generated ID")
		}
		if saved.Name != "deploy script" {
			t.Fatalf("got name %q", saved.Name)
		}
		if saved.Description != "run on web" {
			t.Fatalf("got description %q", saved.Description)
		}
		if saved.Command != "  echo hello\r\n  ls -la" {
			t.Fatalf("got command %q", saved.Command)
		}
		if saved.CreatedAt.IsZero() || !saved.CreatedAt.Equal(saved.UpdatedAt) {
			t.Fatalf("expected matching non-zero timestamps, got created=%v updated=%v", saved.CreatedAt, saved.UpdatedAt)
		}
	})

	t.Run("update preserves CreatedAt and advances UpdatedAt", func(t *testing.T) {
		t.Parallel()
		repo := newMemoryRepository()
		earlier := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
		repo.items["id-1"] = Snippet{ID: "id-1", Name: "old", Command: "echo old", CreatedAt: earlier, UpdatedAt: earlier}
		repo.order = []string{"id-1"}

		svc := New(repo)
		updated, err := svc.Save(ctx, "id-1", Snippet{Name: " new ", Command: "echo new\n", Description: " desc "})
		if err != nil {
			t.Fatalf("update failed: %v", err)
		}
		if updated.ID != "id-1" {
			t.Fatalf("expected ID id-1, got %q", updated.ID)
		}
		if !updated.CreatedAt.Equal(earlier) {
			t.Fatalf("expected CreatedAt preserved (%v), got %v", earlier, updated.CreatedAt)
		}
		if !updated.UpdatedAt.After(earlier) {
			t.Fatalf("expected UpdatedAt after %v, got %v", earlier, updated.UpdatedAt)
		}
		if updated.Name != "new" || updated.Command != "echo new" || updated.Description != "desc" {
			t.Fatalf("unexpected updated fields: %+v", updated)
		}
	})

	t.Run("499 succeeds and 500 hits snippet_limit", func(t *testing.T) {
		t.Parallel()
		repo := newMemoryRepository()
		repo.seedCount(499)
		svc := New(repo)
		if _, err := svc.Save(ctx, "", Snippet{Name: "n500", Command: "echo 500"}); err != nil {
			t.Fatalf("expected 500th snippet to succeed, got %v", err)
		}
		if _, err := svc.Save(ctx, "", Snippet{Name: "n501", Command: "echo 501"}); faultCode(err) != "snippet_limit" {
			t.Fatalf("expected snippet_limit, got %v", err)
		}
	})

	t.Run("repository errors propagate", func(t *testing.T) {
		t.Parallel()
		sentinel := errors.New("storage down")

		repo := newMemoryRepository()
		repo.listErr = sentinel
		if _, err := New(repo).Save(ctx, "", Snippet{Name: "ok", Command: "ls"}); !errors.Is(err, sentinel) {
			t.Fatalf("expected listErr, got %v", err)
		}

		repo = newMemoryRepository()
		if _, err := New(repo).Save(ctx, "missing", Snippet{Name: "ok", Command: "ls"}); faultCode(err) != "snippet_not_found" {
			t.Fatalf("expected snippet_not_found, got %v", err)
		}
		if repo.putCalls != 0 {
			t.Fatalf("expected no PutSnippet after GetSnippet 404, got %d", repo.putCalls)
		}

		repo = newMemoryRepository()
		repo.putErr = sentinel
		if _, err := New(repo).Save(ctx, "", Snippet{Name: "ok", Command: "ls"}); !errors.Is(err, sentinel) {
			t.Fatalf("expected putErr, got %v", err)
		}
	})
}

func TestListOrderAndDelete(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := newMemoryRepository()
	svc := New(repo)

	s1, err := svc.Save(ctx, "", Snippet{Name: "first", Command: "echo 1"})
	if err != nil {
		t.Fatal(err)
	}
	s2, err := svc.Save(ctx, "", Snippet{Name: "second", Command: "echo 2"})
	if err != nil {
		t.Fatal(err)
	}
	list, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}
	if len(list) != 2 || list[0].ID != s1.ID || list[1].ID != s2.ID {
		t.Fatalf("unexpected list order: %+v", list)
	}

	if err := svc.Delete(ctx, s1.ID); err != nil {
		t.Fatalf("delete existing failed: %v", err)
	}
	if err := svc.Delete(ctx, "missing"); faultCode(err) != "snippet_not_found" {
		t.Fatalf("expected snippet_not_found on delete missing, got %v", err)
	}
	after, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("list after delete failed: %v", err)
	}
	if len(after) != 1 || after[0].ID != s2.ID {
		t.Fatalf("unexpected list after delete: %+v", after)
	}

	sentinel := errors.New("list failed")
	repo.listErr = sentinel
	if _, err := svc.List(ctx); !errors.Is(err, sentinel) {
		t.Fatalf("expected list error %v, got %v", sentinel, err)
	}
}
