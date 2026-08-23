package stickers

import (
	"context"
	"strings"
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/infra"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/storage"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// fakeBlobs is an in-memory BlobStore. The tests below are about the sticker
// rules, not about the filesystem, and a real *storage.Storage would leave files
// behind in a temp directory for every run.
type fakeBlobs struct {
	stored  map[string][]byte
	deleted []string
}

func newFakeBlobs() *fakeBlobs { return &fakeBlobs{stored: map[string][]byte{}} }

func (f *fakeBlobs) Store(_ context.Context, data []byte, filename, contentType string) (*storage.FileInfo, error) {
	path := uuid.NewString() + "/" + filename
	f.stored[path] = data
	return &storage.FileInfo{
		ID: uuid.NewString(), Filename: filename, ContentType: contentType,
		Size: int64(len(data)), Path: path, URL: "http://example.invalid/" + path,
		Width: 128, Height: 128,
	}, nil
}

func (f *fakeBlobs) Delete(_ context.Context, path string) error {
	delete(f.stored, path)
	f.deleted = append(f.deleted, path)
	return nil
}

// newTestService builds a sticker Service against the live test database with a
// real permission checker: the point of most of these tests is the gate, so the
// gate has to actually run. A nil cache is supported — every call resolves
// straight from Postgres.
func newTestService(t *testing.T) (*Service, *pgxpool.Pool, *fakeBlobs) {
	t.Helper()
	pool := testutil.Pool(t)
	blobs := newFakeBlobs()
	return NewService(NewRepository(pool), blobs, perms.NewService(pool, nil), nil), pool, blobs
}

// TestStickerLoopCreateUploadLibrarySend walks the whole loop the feature was
// missing: create a pack, upload a sticker into it, add the pack to another
// user's library, and put the sticker on a message.
func TestStickerLoopCreateUploadLibrarySend(t *testing.T) {
	svc, pool, blobs := newTestService(t)
	ctx := context.Background()

	author := testutil.SeedUser(t, pool, "author-"+uuid.NewString()[:8])
	reader := testutil.SeedUser(t, pool, "reader-"+uuid.NewString()[:8])

	// A user-owned pack: no guild, so the creator is the whole ownership model.
	pack, err := svc.CreatePack(ctx, author, uuid.Nil, "my pack", "personal")
	if err != nil {
		t.Fatalf("CreatePack: %v", err)
	}
	if pack.GuildID != nil {
		t.Fatalf("CreatePack with no guild produced a guild pack: %v", pack.GuildID)
	}

	st, err := svc.Upload(ctx, author, pack.ID, "wave", "hello,hi", "image/png", []byte("png-bytes"))
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if st.FormatType != FormatPNG {
		t.Fatalf("format_type = %d, want %d (must agree with content_type)", st.FormatType, FormatPNG)
	}
	if len(blobs.stored) != 1 {
		t.Fatalf("expected the image to be stored, have %d blobs", len(blobs.stored))
	}

	// A user who has not added the pack cannot send from it.
	if _, err := svc.ValidateForSend(ctx, reader, uuid.Nil, st.ID); !errors.IsForbidden(err) {
		t.Fatalf("ValidateForSend before adding to library = %v, want Forbidden", err)
	}

	if err := svc.AddToLibrary(ctx, reader, pack.ID); err != nil {
		t.Fatalf("AddToLibrary: %v", err)
	}

	sendable, err := svc.ValidateForSend(ctx, reader, uuid.Nil, st.ID)
	if err != nil {
		t.Fatalf("ValidateForSend after adding to library: %v", err)
	}
	if sendable.ID != st.ID {
		t.Fatalf("ValidateForSend returned sticker %s, want %s", sendable.ID, st.ID)
	}

	// Send it: a room message carrying the sticker must persist and read back.
	room := testutil.SeedRoom(t, pool, author, 0)
	testutil.SeedMembership(t, pool, room, reader, "member")
	msgID := infra.NewSnowflakeGenerator(1).Generate()
	if _, err := pool.Exec(ctx,
		`INSERT INTO messages (id, room_id, author_id, content, sticker_id) VALUES ($1,$2,$3,'',$4)`,
		msgID, room, reader, st.ID); err != nil {
		t.Fatalf("insert message with sticker: %v", err)
	}

	var got uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT sticker_id FROM messages WHERE id = $1`, msgID).Scan(&got); err != nil {
		t.Fatalf("read back sticker_id: %v", err)
	}
	if got != st.ID {
		t.Fatalf("stored sticker_id = %s, want %s", got, st.ID)
	}

	// And the library read path reports it.
	library, err := svc.Library(ctx, reader)
	if err != nil {
		t.Fatalf("Library: %v", err)
	}
	if len(library) != 1 || len(library[0].Stickers) != 1 || library[0].Stickers[0].ID != st.ID {
		t.Fatalf("Library = %+v, want one pack holding the uploaded sticker", library)
	}
	if !library[0].InLibrary {
		t.Fatalf("Library entry not marked as in-library")
	}
}

// TestGuildPackRequiresManageExpressions asserts a guild's stickers are managed
// under the permission that exists for exactly that, and that an ordinary member
// can still send from the guild's pack without adding it.
func TestGuildPackRequiresManageExpressions(t *testing.T) {
	svc, pool, _ := newTestService(t)
	ctx := context.Background()

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	member := testutil.SeedUser(t, pool, "member-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	channel := testutil.SeedChannel(t, pool, guild, owner, 0)
	testutil.SeedGuildMembership(t, pool, guild, owner, "member")
	testutil.SeedGuildMembership(t, pool, guild, member, "member")

	// The guild owner resolves to every permission, so no role grant is needed.
	pack, err := svc.CreatePack(ctx, owner, guild, "guild pack", "")
	if err != nil {
		t.Fatalf("CreatePack as owner: %v", err)
	}
	if pack.GuildID == nil || *pack.GuildID != guild {
		t.Fatalf("pack.GuildID = %v, want %v", pack.GuildID, guild)
	}

	if _, err := svc.CreatePack(ctx, member, guild, "sneaky", ""); !errors.IsForbidden(err) {
		t.Fatalf("CreatePack as plain member = %v, want Forbidden", err)
	}

	st, err := svc.Upload(ctx, owner, pack.ID, "party", "", "image/gif", []byte("gif-bytes"))
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if st.FormatType != FormatGIF {
		t.Fatalf("format_type = %d, want %d", st.FormatType, FormatGIF)
	}

	if _, err := svc.Upload(ctx, member, pack.ID, "sneaky", "", "image/png", []byte("x")); !errors.IsForbidden(err) {
		t.Fatalf("Upload as plain member = %v, want Forbidden", err)
	}

	// A member may send the guild's own sticker without adding the pack: that is
	// the whole point of a guild pack.
	if _, err := svc.ValidateForSend(ctx, member, channel, st.ID); err != nil {
		t.Fatalf("ValidateForSend for a guild member in the owning guild: %v", err)
	}

	// But not in someone else's guild.
	otherOwner := testutil.SeedUser(t, pool, "other-"+uuid.NewString()[:8])
	otherChannel := testutil.SeedRoom(t, pool, otherOwner, 0)
	if _, err := svc.ValidateForSend(ctx, member, otherChannel, st.ID); !errors.IsForbidden(err) {
		t.Fatalf("ValidateForSend in an unrelated guild = %v, want Forbidden", err)
	}
}

// TestUploadRejectsOversizedAndBadTypes pins the two limits that keep a sticker
// pack from becoming an image host.
func TestUploadRejectsOversizedAndBadTypes(t *testing.T) {
	svc, pool, _ := newTestService(t)
	ctx := context.Background()

	author := testutil.SeedUser(t, pool, "author-"+uuid.NewString()[:8])
	pack, err := svc.CreatePack(ctx, author, uuid.Nil, "pack", "")
	if err != nil {
		t.Fatalf("CreatePack: %v", err)
	}

	oversized := make([]byte, MaxStickerSize+1)
	if _, err := svc.Upload(ctx, author, pack.ID, "big", "", "image/png", oversized); !errors.IsBadRequest(err) {
		t.Fatalf("oversized upload = %v, want BadRequest", err)
	}
	if _, err := svc.Upload(ctx, author, pack.ID, "wrong", "", "image/jpeg", []byte("x")); !errors.IsBadRequest(err) {
		t.Fatalf("jpeg upload = %v, want BadRequest", err)
	}
	if _, err := svc.Upload(ctx, author, pack.ID, "has space", "", "image/png", []byte("x")); !errors.IsBadRequest(err) {
		t.Fatalf("bad name upload = %v, want BadRequest", err)
	}
	if _, err := svc.Upload(ctx, author, pack.ID, strings.Repeat("x", 65), "", "image/png", []byte("x")); !errors.IsBadRequest(err) {
		t.Fatalf("overlong name upload = %v, want BadRequest", err)
	}
}

// TestDeleteStickerLeavesMessagesIntact asserts the ON DELETE SET NULL contract:
// deleting a sticker must not delete the messages that carried it.
func TestDeleteStickerLeavesMessagesIntact(t *testing.T) {
	svc, pool, blobs := newTestService(t)
	ctx := context.Background()

	author := testutil.SeedUser(t, pool, "author-"+uuid.NewString()[:8])
	room := testutil.SeedRoom(t, pool, author, 0)
	testutil.SeedMembership(t, pool, room, author, "member")

	pack, err := svc.CreatePack(ctx, author, uuid.Nil, "pack", "")
	if err != nil {
		t.Fatalf("CreatePack: %v", err)
	}
	st, err := svc.Upload(ctx, author, pack.ID, "wave", "", "image/png", []byte("png"))
	if err != nil {
		t.Fatalf("Upload: %v", err)
	}

	msgID := infra.NewSnowflakeGenerator(2).Generate()
	if _, err := pool.Exec(ctx,
		`INSERT INTO messages (id, room_id, author_id, content, sticker_id) VALUES ($1,$2,$3,'hi',$4)`,
		msgID, room, author, st.ID); err != nil {
		t.Fatalf("insert message: %v", err)
	}

	if err := svc.DeleteSticker(ctx, author, st.ID); err != nil {
		t.Fatalf("DeleteSticker: %v", err)
	}
	if len(blobs.deleted) != 1 {
		t.Fatalf("expected the blob to be cleaned up, deleted=%v", blobs.deleted)
	}

	var content string
	var stickerID *uuid.UUID
	if err := pool.QueryRow(ctx,
		`SELECT content, sticker_id FROM messages WHERE id = $1`, msgID).Scan(&content, &stickerID); err != nil {
		t.Fatalf("message disappeared with its sticker: %v", err)
	}
	if content != "hi" || stickerID != nil {
		t.Fatalf("content=%q sticker_id=%v, want the message intact with a NULL sticker", content, stickerID)
	}
}
