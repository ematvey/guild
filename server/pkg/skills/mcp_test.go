package skills

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

func TestServedAgentSkillName(t *testing.T) {
	cases := []struct {
		name        string
		frontmatter any
		slug        string
		want        string
	}{
		{"valid frontmatter kept", "author-chosen-name", "slug-name", "author-chosen-name"},
		{"missing frontmatter uses valid slug", nil, "pdf-processing", "pdf-processing"},
		{"uppercase frontmatter falls back to slug", "PDF-Processing", "pdf-processing", "pdf-processing"},
		{"space frontmatter falls back to slug", "Invalid Name", "invalid-name", "invalid-name"},
		{"leading hyphen invalid", "-pdf", "pdf", "pdf"},
		{"trailing hyphen invalid", "pdf-", "pdf", "pdf"},
		{"consecutive hyphen invalid", "pdf--processing", "pdf-processing", "pdf-processing"},
		{"too long frontmatter invalid", strings.Repeat("a", 65), "short-slug", "short-slug"},
		{"numeric frontmatter invalid", 42, "short-slug", "short-slug"},
		{"invalid slug normalized", nil, "bad_slug--name", "bad-slug-name"},
		{"slug leading and trailing hyphens normalized", "Invalid Name", "-lead--trail-", "lead-trail"},
		{"all invalid normalized to skill", nil, "---", "skill"},
		{"too long slug truncated", nil, strings.Repeat("a", 64) + "_b", strings.Repeat("a", 64)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := servedAgentSkillName(tc.frontmatter, tc.slug); got != tc.want {
				t.Fatalf("servedAgentSkillName(%v, %q) = %q, want %q", tc.frontmatter, tc.slug, got, tc.want)
			}
		})
	}
}

func TestListPublishedSkillsServesConformantNames(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, display_name, password_hash, role)
		 VALUES ($1, $2, 'alice@example.com', 'Alice Example', '', 'member')`,
		userID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	svc := NewService(NewStore(pool), s3.NewMemoryStore())
	actor := Actor{OrgID: orgID, UserID: userID, Role: "member", Label: "Alice Example"}

	validMD := "---\nname: author-chosen-name\ndescription: Valid frontmatter name\nlicense: MIT\n---\n# Valid\n"
	missingMD := "---\ndescription: Missing name\nowner: platform\n---\n# Missing\n"
	invalidMD := "---\nname: Invalid Name\ndescription: Invalid frontmatter name\ncompatibility: Requires git\n---\n# Invalid\n"
	slugMD := "---\ndescription: Slug needs normalization\nlicense: Apache-2.0\n---\n# Normalized\n"

	plainMD := "# Plain\n"
	extraGuide := "keep these bytes\n"
	for _, tc := range []struct {
		slug, desc, body string
		extra            map[string]string
	}{
		{"valid-entry", "Valid frontmatter name", validMD, map[string]string{"notes/guide.txt": extraGuide}},
		{"missing-name", "Missing name", missingMD, nil},
		{"invalid-name", "Invalid frontmatter name", invalidMD, nil},
		{"bad_slug--name", "Slug needs normalization", slugMD, nil},
		{"plain-skill", "Plain skill", plainMD, nil},
	} {
		if _, err := svc.PublishSkill(ctx, actor, tc.slug, tc.desc, tc.body, tc.extra, nil); err != nil {
			t.Fatalf("PublishSkill %s: %v", tc.slug, err)
		}
	}

	items, err := svc.ListPublishedSkills(ctx, orgID, userID)
	if err != nil {
		t.Fatalf("ListPublishedSkills: %v", err)
	}
	bySlug := map[string]PublishedSkill{}
	for _, item := range items {
		bySlug[item.Slug] = item
	}

	check := func(slug, wantName string, preservedKey string, preservedValue any) {
		t.Helper()
		item, ok := bySlug[slug]
		if !ok {
			t.Fatalf("missing published skill %q in %+v", slug, items)
		}
		if item.Name != wantName || item.Frontmatter["name"] != wantName {
			t.Fatalf("skill %q name = %q frontmatter name = %v, want %q", slug, item.Name, item.Frontmatter["name"], wantName)
		}
		if preservedKey != "" && item.Frontmatter[preservedKey] != preservedValue {
			t.Fatalf("skill %q frontmatter[%q] = %v, want %v", slug, preservedKey, item.Frontmatter[preservedKey], preservedValue)
		}
	}
	check("valid-entry", "author-chosen-name", "license", "MIT")
	check("missing-name", "missing-name", "owner", "platform")
	check("invalid-name", "invalid-name", "compatibility", "Requires git")
	check("bad_slug--name", "bad-slug-name", "license", "Apache-2.0")
	check("plain-skill", "plain-skill", "description", "Plain skill")

	for _, tc := range []struct {
		slug, body string
	}{
		{"valid-entry", "# Valid\n"},
		{"missing-name", "# Missing\n"},
		{"invalid-name", "# Invalid\n"},
		{"bad_slug--name", "# Normalized\n"},
		{"plain-skill", plainMD},
	} {
		t.Run(tc.slug, func(t *testing.T) {
			item := bySlug[tc.slug]
			raw, contentType, err := svc.ReadPublishedSkillFile(ctx, orgID, userID, tc.slug, "SKILL.md")
			if err != nil {
				t.Fatalf("ReadPublishedSkillFile: %v", err)
			}
			if contentType != "text/markdown" {
				t.Fatalf("content type = %q", contentType)
			}
			parsedFM, body, ok := splitSkillMarkdown(string(raw))
			if !ok {
				t.Fatalf("served SKILL.md has no frontmatter: %q", string(raw))
			}
			if !reflect.DeepEqual(item.Frontmatter, parsedFM) {
				t.Fatalf("entry frontmatter %#v != parsed served frontmatter %#v", item.Frontmatter, parsedFM)
			}
			if body != tc.body {
				t.Fatalf("served body = %q, want %q", body, tc.body)
			}
			if parsedFM["name"] != item.Name {
				t.Fatalf("served name = %v, entry name = %q", parsedFM["name"], item.Name)
			}
			if desc, _ := parsedFM["description"].(string); desc == "" {
				t.Fatalf("served frontmatter description is empty: %#v", parsedFM)
			}
			var file *PublishedSkillFile
			for i := range item.Files {
				if item.Files[i].Path == "SKILL.md" {
					file = &item.Files[i]
				}
			}
			if file == nil {
				t.Fatalf("SKILL.md entry missing from %+v", item.Files)
			}
			if file.Size != len(raw) {
				t.Fatalf("SKILL.md size = %d, served bytes = %d", file.Size, len(raw))
			}
			if file.Digest != "sha256:"+crypto.SHA256Hex(raw) {
				t.Fatalf("SKILL.md digest = %q, served digest = %q", file.Digest, "sha256:"+crypto.SHA256Hex(raw))
			}
		})
	}

	extra, contentType, err := svc.ReadPublishedSkillFile(ctx, orgID, userID, "valid-entry", "notes/guide.txt")
	if err != nil {
		t.Fatalf("ReadPublishedSkillFile extra: %v", err)
	}
	if contentType != "text/plain; charset=utf-8" || string(extra) != extraGuide {
		t.Fatalf("extra file changed: type=%q bytes=%q", contentType, string(extra))
	}
}
