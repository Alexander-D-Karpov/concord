package emoji

import (
	"context"
	"strings"
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/storage"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// fakeBlobs is an in-memory BlobStore; these tests are about the emoji rules,
// not the filesystem.
type fakeBlobs struct{ stored map[string][]byte }

func newFakeBlobs() *fakeBlobs { return &fakeBlobs{stored: map[string][]byte{}} }

func (f *fakeBlobs) Store(_ context.Context, data []byte, filename, contentType string) (*storage.FileInfo, error) {
	path := uuid.NewString() + "/" + filename
	f.stored[path] = data
	return &storage.FileInfo{
		Filename: filename, ContentType: contentType, Size: int64(len(data)),
		Path: path, URL: "http://example.invalid/" + path,
	}, nil
}

func (f *fakeBlobs) Delete(_ context.Context, path string) error {
	delete(f.stored, path)
	return nil
}

// newTestService builds an emoji Service against the live test database with a
// real permission checker, since the gate is what most of these tests exercise.
func newTestService(t *testing.T) (*Service, *pgxpool.Pool) {
	t.Helper()
	pool := testutil.Pool(t)
	return NewService(NewRepository(pool), newFakeBlobs(), perms.NewService(pool, nil), nil), pool
}

// TestCreateRequiresManageExpressions pins the management gate to the bit that
// exists for it.
func TestCreateRequiresManageExpressions(t *testing.T) {
	svc, pool := newTestService(t)
	ctx := context.Background()

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	member := testutil.SeedUser(t, pool, "member-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	testutil.SeedGuildMembership(t, pool, guild, owner, "member")
	testutil.SeedGuildMembership(t, pool, guild, member, "member")

	// The guild owner resolves to every permission.
	e, err := svc.Create(ctx, owner, guild, "tada", "image/png", []byte("png"))
	if err != nil {
		t.Fatalf("Create as owner: %v", err)
	}
	if e.GuildID == nil || *e.GuildID != guild {
		t.Fatalf("emoji.GuildID = %v, want %v", e.GuildID, guild)
	}

	if _, err := svc.Create(ctx, member, guild, "sneaky", "image/png", []byte("png")); !errors.IsForbidden(err) {
		t.Fatalf("Create as plain member = %v, want Forbidden", err)
	}
	if err := svc.Delete(ctx, member, e.ID); !errors.IsForbidden(err) {
		t.Fatalf("Delete as plain member = %v, want Forbidden", err)
	}

	// A member can still read the palette.
	list, err := svc.List(ctx, member, guild)
	if err != nil {
		t.Fatalf("List as member: %v", err)
	}
	if len(list) != 1 || list[0].ID != e.ID {
		t.Fatalf("List = %+v, want the one created emoji", list)
	}

	// A non-member cannot.
	outsider := testutil.SeedUser(t, pool, "outsider-"+uuid.NewString()[:8])
	if _, err := svc.List(ctx, outsider, guild); !errors.IsForbidden(err) {
		t.Fatalf("List as non-member = %v, want Forbidden", err)
	}
}

// TestCreateRejectsBadInput covers the name, type and size rules, including the
// name characters that would otherwise let an emoji forge a mention.
func TestCreateRejectsBadInput(t *testing.T) {
	svc, pool := newTestService(t)
	ctx := context.Background()

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	testutil.SeedGuildMembership(t, pool, guild, owner, "member")

	cases := []struct {
		name        string
		emojiName   string
		contentType string
		data        []byte
	}{
		{"single character name", "a", "image/png", []byte("x")},
		{"name with a colon", "ta:da", "image/png", []byte("x")},
		{"name with an at sign", "ta@da", "image/png", []byte("x")},
		{"name with a space", "ta da", "image/png", []byte("x")},
		{"unsupported type", "tada", "image/jpeg", []byte("x")},
		{"empty image", "tada", "image/png", nil},
		{"oversized image", "tada", "image/png", make([]byte, MaxEmojiSize+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.Create(ctx, owner, guild, tc.emojiName, tc.contentType, tc.data); !errors.IsBadRequest(err) {
				t.Fatalf("Create(%q, %q) = %v, want BadRequest", tc.emojiName, tc.contentType, err)
			}
		})
	}

	if _, err := svc.Create(ctx, owner, uuid.Nil, "tada", "image/png", []byte("x")); !errors.IsBadRequest(err) {
		t.Fatalf("Create with no guild = %v, want BadRequest (instance-wide emoji are out of band)", err)
	}
}

// TestCreateRejectsDuplicateName asserts the case-folded uniqueness the index
// enforces surfaces as a clean Conflict.
func TestCreateRejectsDuplicateName(t *testing.T) {
	svc, pool := newTestService(t)
	ctx := context.Background()

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	testutil.SeedGuildMembership(t, pool, guild, owner, "member")

	if _, err := svc.Create(ctx, owner, guild, "tada", "image/png", []byte("x")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := svc.Create(ctx, owner, guild, "TADA", "image/png", []byte("x")); !errors.IsConflict(err) {
		t.Fatalf("Create with a case variant = %v, want Conflict", err)
	}
}

// TestResolveForSendRewritesOwnGuildOnly asserts a shortcode reaches only the
// sending guild's palette, and that an unknown name is left as literal text.
func TestResolveForSendRewritesOwnGuildOnly(t *testing.T) {
	svc, pool := newTestService(t)
	ctx := context.Background()

	ownerA := testutil.SeedUser(t, pool, "ownera-"+uuid.NewString()[:8])
	ownerB := testutil.SeedUser(t, pool, "ownerb-"+uuid.NewString()[:8])
	guildA := testutil.SeedGuild(t, pool, ownerA)
	guildB := testutil.SeedGuild(t, pool, ownerB)
	testutil.SeedGuildMembership(t, pool, guildA, ownerA, "member")
	testutil.SeedGuildMembership(t, pool, guildB, ownerB, "member")

	mine, err := svc.Create(ctx, ownerA, guildA, "tada", "image/png", []byte("x"))
	if err != nil {
		t.Fatalf("Create in guild A: %v", err)
	}
	if _, err := svc.Create(ctx, ownerB, guildB, "wave", "image/png", []byte("x")); err != nil {
		t.Fatalf("Create in guild B: %v", err)
	}

	out, ids, err := svc.ResolveForSend(ctx, guildA, "party :tada: not :wave:")
	if err != nil {
		t.Fatalf("ResolveForSend: %v", err)
	}
	if want := "party " + Render("tada", mine.ID) + " not :wave:"; out != want {
		t.Fatalf("ResolveForSend = %q, want %q", out, want)
	}
	if len(ids) != 1 || ids[0] != mine.ID {
		t.Fatalf("ids = %v, want [%v]", ids, mine.ID)
	}

	// And the ids are recordable against a message.
	if err := svc.Repo().AttachToMessage(ctx, 1234, "room", ids); err != nil {
		t.Fatalf("AttachToMessage: %v", err)
	}
	if err := svc.Repo().AttachToMessage(ctx, 1234, "room", ids); err != nil {
		t.Fatalf("AttachToMessage is not idempotent: %v", err)
	}
}

// TestValidateReactionExternalEmoji covers the cross-guild rule: an emoji from
// another guild needs USE_EXTERNAL_EMOJI *and* membership of that guild.
func TestValidateReactionExternalEmoji(t *testing.T) {
	svc, pool := newTestService(t)
	ctx := context.Background()

	ownerA := testutil.SeedUser(t, pool, "ownera-"+uuid.NewString()[:8])
	ownerB := testutil.SeedUser(t, pool, "ownerb-"+uuid.NewString()[:8])
	guildA := testutil.SeedGuild(t, pool, ownerA)
	guildB := testutil.SeedGuild(t, pool, ownerB)
	testutil.SeedGuildMembership(t, pool, guildA, ownerA, "member")
	testutil.SeedGuildMembership(t, pool, guildB, ownerB, "member")

	foreign, err := svc.Create(ctx, ownerB, guildB, "wave", "image/png", []byte("x"))
	if err != nil {
		t.Fatalf("Create in guild B: %v", err)
	}
	ref := CustomRef(foreign.ID)

	// Unicode always passes and needs no lookup.
	if got, err := svc.ValidateReaction(ctx, ownerA, guildA, permissions.DefaultEveryone, "👍"); err != nil || got != "👍" {
		t.Fatalf("ValidateReaction(unicode) = %q, %v", got, err)
	}
	if _, err := svc.ValidateReaction(ctx, ownerA, guildA, permissions.DefaultEveryone, "hello"); !errors.IsBadRequest(err) {
		t.Fatalf("ValidateReaction(prose) = %v, want BadRequest", err)
	}
	if _, err := svc.ValidateReaction(ctx, ownerA, guildA, permissions.DefaultEveryone,
		CustomRef(uuid.New())); !errors.IsNotFound(err) {
		t.Fatalf("ValidateReaction(unknown custom) = %v, want NotFound", err)
	}

	// ownerA holds USE_EXTERNAL_EMOJI (it is in the @everyone baseline) but is not
	// in guild B, so the emoji is still out of reach.
	if _, err := svc.ValidateReaction(ctx, ownerA, guildA, permissions.DefaultEveryone, ref); !errors.IsForbidden(err) {
		t.Fatalf("ValidateReaction across guilds without membership = %v, want Forbidden", err)
	}

	// Joining guild B makes it usable.
	testutil.SeedGuildMembership(t, pool, guildB, ownerA, "member")
	if got, err := svc.ValidateReaction(ctx, ownerA, guildA, permissions.DefaultEveryone, ref); err != nil || got != ref {
		t.Fatalf("ValidateReaction after joining = %q, %v; want %q", got, err, ref)
	}

	// Without the permission it is refused even with membership.
	noExternal := permissions.DefaultEveryone &^ permissions.UseExternalEmoji
	if _, err := svc.ValidateReaction(ctx, ownerA, guildA, noExternal, ref); !errors.IsForbidden(err) {
		t.Fatalf("ValidateReaction without USE_EXTERNAL_EMOJI = %v, want Forbidden", err)
	}

	// The emoji's own guild needs neither.
	if _, err := svc.ValidateReaction(ctx, ownerB, guildB, noExternal, ref); err != nil {
		t.Fatalf("ValidateReaction in the owning guild: %v", err)
	}
}

// TestPerGuildCap asserts a guild cannot upload without limit behind one
// MANAGE_EXPRESSIONS grant.
func TestPerGuildCap(t *testing.T) {
	svc, pool := newTestService(t)
	ctx := context.Background()

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	testutil.SeedGuildMembership(t, pool, guild, owner, "member")

	// Fill the static allowance directly; the cap is read from the table.
	for i := 0; i < MaxStaticPerGuild; i++ {
		if _, err := svc.Repo().Insert(ctx, Emoji{
			GuildID: &guild, Name: "e" + strings.Repeat("x", i%20) + uuid.NewString()[:6],
			FileURL: "u", ContentType: "image/png", CreatorID: owner,
		}); err != nil {
			t.Fatalf("seed emoji %d: %v", i, err)
		}
	}
	if _, err := svc.Create(ctx, owner, guild, "onemore", "image/png", []byte("x")); !errors.IsBadRequest(err) {
		t.Fatalf("Create past the cap = %v, want BadRequest", err)
	}
	// An animated one still fits: the two allowances are counted separately.
	if _, err := svc.Create(ctx, owner, guild, "animated", "image/gif", []byte("x")); err != nil {
		t.Fatalf("Create animated within its own allowance: %v", err)
	}
}
