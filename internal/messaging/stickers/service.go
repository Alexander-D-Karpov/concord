package stickers

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/storage"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	// MaxStickerSize caps a sticker upload.
	//
	// storage.MaxImageSize is 10MB, which is three orders of magnitude more than
	// a sticker needs. The tighter bound lives here rather than in the storage
	// package so lowering it does not also shrink avatars and attachments.
	MaxStickerSize = 512 * 1024

	// MaxStickersPerPack caps a pack. The limit exists so one pack cannot become
	// an unbounded image host behind a single MANAGE_EXPRESSIONS grant.
	MaxStickersPerPack = 30

	// MaxPackNameLength bounds a pack name; sticker_packs.name is VARCHAR(64).
	MaxPackNameLength = 64
	// MaxPackDescriptionLength bounds a pack description.
	MaxPackDescriptionLength = 512
)

// Format codes for stickers.format_type. They are Concord's own, not Discord's,
// and are mirrored by the stickers_format_content_sync CHECK in migration 031 —
// changing one without the other makes every upload violate the constraint.
const (
	FormatPNG  = 1
	FormatWebP = 2
	FormatGIF  = 3
)

// allowedContentTypes maps the accepted image types to their format code.
// image/jpeg is absent for the same reason as in the emoji package: stickers
// need transparency.
var allowedContentTypes = map[string]int{
	"image/png":  FormatPNG,
	"image/webp": FormatWebP,
	"image/gif":  FormatGIF,
}

// stickerNameRE mirrors the stickers_name_chk CHECK from migration 031, so a bad
// name is a clean BadRequest instead of a constraint violation.
var stickerNameRE = regexp.MustCompile(`^[a-zA-Z0-9_]{2,64}$`)

// FormatForContentType returns the stickers.format_type code for a content type,
// or 0 when the type is not a supported sticker format.
func FormatForContentType(contentType string) int { return allowedContentTypes[contentType] }

// BlobStore is the subset of *storage.Storage this package uses, declared as an
// interface so a test can supply an in-memory store.
type BlobStore interface {
	// Store writes data and returns where it landed.
	Store(ctx context.Context, data []byte, filename, contentType string) (*storage.FileInfo, error)
	// Delete removes a stored blob by its storage-relative path.
	Delete(ctx context.Context, path string) error
}

// Service is the sticker business logic: pack and sticker lifecycle, library
// membership, the permission gates around them, and send-time validation.
//
// blobs may be nil (uploads then fail with a clear error) and logger may be nil.
type Service struct {
	repo   *Repository
	blobs  BlobStore
	perms  perms.Checker
	logger *zap.Logger
}

// NewService assembles the sticker Service from its collaborators.
func NewService(repo *Repository, blobs BlobStore, pc perms.Checker, logger *zap.Logger) *Service {
	return &Service{repo: repo, blobs: blobs, perms: pc, logger: logger}
}

// Repo exposes the repository to read paths that have already been authorized.
func (s *Service) Repo() *Repository { return s.repo }

// checker returns the installed permission checker or an error. It fails closed:
// an unwired checker refuses to manage guild packs.
func (s *Service) checker() (perms.Checker, error) {
	if s.perms == nil {
		return nil, errors.Internal("permission checker not configured", nil)
	}
	return s.perms, nil
}

// requireManage authorizes managing a pack.
//
// A guild pack needs MANAGE_EXPRESSIONS in that guild. A user-owned pack needs
// only that the caller created it — there is no guild to hold a permission in,
// and the creator is the whole ownership model for those.
func (s *Service) requireManage(ctx context.Context, actorID uuid.UUID, p Pack) error {
	if p.GuildID == nil {
		if p.CreatorID != actorID {
			return errors.Forbidden("not your sticker pack")
		}
		return nil
	}
	pc, err := s.checker()
	if err != nil {
		return err
	}
	return pc.RequireGuild(ctx, *p.GuildID, actorID, permissions.ManageExpressions)
}

// CreatePack creates an empty pack.
//
// A zero guildID creates a pack owned by the caller; a non-zero one creates a
// guild pack and requires MANAGE_EXPRESSIONS there.
func (s *Service) CreatePack(ctx context.Context, actorID, guildID uuid.UUID, name, description string) (Pack, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > MaxPackNameLength {
		return Pack{}, errors.BadRequest(fmt.Sprintf("pack name must be 1-%d characters", MaxPackNameLength))
	}
	if len(description) > MaxPackDescriptionLength {
		return Pack{}, errors.BadRequest("pack description too long")
	}

	var guild *uuid.UUID
	if guildID != uuid.Nil {
		pc, err := s.checker()
		if err != nil {
			return Pack{}, err
		}
		if err := pc.RequireGuild(ctx, guildID, actorID, permissions.ManageExpressions); err != nil {
			return Pack{}, err
		}
		guild = &guildID
	}

	return s.repo.InsertPack(ctx, Pack{
		GuildID: guild, Name: name, Description: description, CreatorID: actorID,
	})
}

// DeletePack removes a pack, its stickers and every library entry pointing at
// it, and deletes the stored images.
func (s *Service) DeletePack(ctx context.Context, actorID, packID uuid.UUID) error {
	p, err := s.repo.GetPack(ctx, packID)
	if err != nil {
		return err
	}
	if err := s.requireManage(ctx, actorID, p); err != nil {
		return err
	}

	doomed, err := s.repo.DeletePack(ctx, packID)
	if err != nil {
		return err
	}
	for _, st := range doomed {
		s.dropBlob(ctx, st.FilePath)
	}
	return nil
}

// Upload adds one sticker to a pack.
//
// The image is validated and capped here rather than by the storage layer,
// because "small enough to be a sticker" is a product rule and storage's limits
// are about the filesystem.
func (s *Service) Upload(ctx context.Context, actorID, packID uuid.UUID, name, tags, contentType string, data []byte) (Sticker, error) {
	p, err := s.repo.GetPack(ctx, packID)
	if err != nil {
		return Sticker{}, err
	}
	if err := s.requireManage(ctx, actorID, p); err != nil {
		return Sticker{}, err
	}

	name = strings.TrimSpace(name)
	if !stickerNameRE.MatchString(name) {
		return Sticker{}, errors.BadRequest("sticker name must be 2-64 characters of [a-zA-Z0-9_]")
	}
	format, ok := allowedContentTypes[contentType]
	if !ok {
		return Sticker{}, errors.BadRequest("sticker must be image/png, image/webp or image/gif")
	}
	if len(data) == 0 {
		return Sticker{}, errors.BadRequest("sticker image is empty")
	}
	if len(data) > MaxStickerSize {
		return Sticker{}, errors.BadRequest(fmt.Sprintf("sticker too large (max %d bytes)", MaxStickerSize))
	}

	count, err := s.repo.CountStickers(ctx, packID)
	if err != nil {
		return Sticker{}, errors.Internal("count stickers failed", err)
	}
	if count >= MaxStickersPerPack {
		return Sticker{}, errors.BadRequest(fmt.Sprintf("pack is full (max %d stickers)", MaxStickersPerPack))
	}

	if s.blobs == nil {
		return Sticker{}, errors.Internal("blob store not configured", nil)
	}
	info, err := s.blobs.Store(ctx, data, name+extensionFor(contentType), contentType)
	if err != nil {
		return Sticker{}, errors.BadRequest("store sticker image: " + err.Error())
	}

	st, err := s.repo.InsertSticker(ctx, Sticker{
		PackID: packID, Name: name, Tags: tags, FormatType: format,
		FileURL: info.URL, FilePath: info.Path, ContentType: contentType,
		Width: info.Width, Height: info.Height,
	})
	if err != nil {
		// The blob is written but the row is not; drop it so a rejected name does
		// not leak a file.
		s.dropBlob(ctx, info.Path)
		return Sticker{}, err
	}
	return st, nil
}

// DeleteSticker removes one sticker and its stored image. Messages already
// carrying it keep their row: the foreign key is ON DELETE SET NULL.
func (s *Service) DeleteSticker(ctx context.Context, actorID, stickerID uuid.UUID) error {
	st, err := s.repo.GetSticker(ctx, stickerID)
	if err != nil {
		return err
	}
	p, err := s.repo.GetPack(ctx, st.PackID)
	if err != nil {
		return err
	}
	if err := s.requireManage(ctx, actorID, p); err != nil {
		return err
	}

	deleted, err := s.repo.DeleteSticker(ctx, stickerID)
	if err != nil {
		return err
	}
	s.dropBlob(ctx, deleted.FilePath)
	return nil
}

// AddToLibrary puts a pack in the caller's library so its stickers become
// sendable anywhere.
//
// A guild pack may only be added by a member of that guild, which is what stops
// the library from being a way to read a private guild's expressions. A
// user-owned pack is addable by anyone who knows its id — that is the sharing
// model for personal packs.
func (s *Service) AddToLibrary(ctx context.Context, actorID, packID uuid.UUID) error {
	p, err := s.repo.GetPack(ctx, packID)
	if err != nil {
		return err
	}
	if p.GuildID != nil {
		pc, err := s.checker()
		if err != nil {
			return err
		}
		if err := pc.RequireGuild(ctx, *p.GuildID, actorID, permissions.ViewChannel); err != nil {
			return err
		}
	}
	return s.repo.AddToLibrary(ctx, actorID, packID)
}

// RemoveFromLibrary drops a pack from the caller's library. Removing a pack that
// is not there is a no-op, so the call is idempotent.
func (s *Service) RemoveFromLibrary(ctx context.Context, actorID, packID uuid.UUID) error {
	return s.repo.RemoveFromLibrary(ctx, actorID, packID)
}

// ListPacks browses a guild's packs, or the caller's own user-owned packs when
// guildID is zero, with each pack's stickers and library membership loaded.
func (s *Service) ListPacks(ctx context.Context, actorID, guildID uuid.UUID) ([]Pack, error) {
	var guild, creator *uuid.UUID
	if guildID != uuid.Nil {
		pc, err := s.checker()
		if err != nil {
			return nil, err
		}
		if err := pc.RequireGuild(ctx, guildID, actorID, permissions.ViewChannel); err != nil {
			return nil, err
		}
		guild = &guildID
	} else {
		creator = &actorID
	}

	packs, err := s.repo.ListPacksByGuild(ctx, guild, creator)
	if err != nil {
		return nil, errors.Internal("list sticker packs failed", err)
	}
	return s.decorate(ctx, actorID, packs, true)
}

// Library returns the packs in the caller's library with their stickers loaded.
// This is the "packs I can send from" question, distinct from ListPacks' "packs
// this guild owns".
func (s *Service) Library(ctx context.Context, actorID uuid.UUID) ([]Pack, error) {
	packs, err := s.repo.ListLibraryPacks(ctx, actorID)
	if err != nil {
		return nil, errors.Internal("list sticker library failed", err)
	}
	return s.decorate(ctx, actorID, packs, false)
}

// decorate loads every pack's stickers in one query and, when withLibrary is
// set, marks which packs are in the caller's library.
//
// Both loops are batched deliberately: the previous implementation issued a
// query per pack and dropped any pack whose sticker load failed, which turned a
// transient database error into "that pack has silently vanished".
func (s *Service) decorate(ctx context.Context, actorID uuid.UUID, packs []Pack, withLibrary bool) ([]Pack, error) {
	if len(packs) == 0 {
		return packs, nil
	}
	ids := make([]uuid.UUID, len(packs))
	for i, p := range packs {
		ids[i] = p.ID
	}

	all, err := s.repo.ListStickers(ctx, ids...)
	if err != nil {
		return nil, errors.Internal("list stickers failed", err)
	}
	byPack := make(map[uuid.UUID][]Sticker, len(packs))
	for _, st := range all {
		byPack[st.PackID] = append(byPack[st.PackID], st)
	}

	var inLibrary map[uuid.UUID]bool
	if withLibrary {
		inLibrary, err = s.repo.LibraryPackIDs(ctx, actorID, ids)
		if err != nil {
			return nil, errors.Internal("load sticker library failed", err)
		}
	}

	for i := range packs {
		packs[i].Stickers = byPack[packs[i].ID]
		if withLibrary {
			packs[i].InLibrary = inLibrary[packs[i].ID]
		}
	}
	return packs, nil
}

// ValidateForSend answers whether actorID may put stickerID on a message in
// channelID, returning the sticker to record.
//
// This is the one place the rule lives, so the room and DM send paths cannot
// drift apart. The rule: the sticker must exist and be available, and its pack
// must be either in the caller's library or owned by the guild the message is
// being sent to. The second clause is what makes a guild's own stickers usable
// without every member adding the pack first.
//
// channelID may be zero for a DM, where there is no guild: only the library
// clause applies. A denial is Forbidden, not NotFound — the caller already knows
// the sticker exists, they picked it.
func (s *Service) ValidateForSend(ctx context.Context, actorID, channelID, stickerID uuid.UUID) (Sticker, error) {
	st, err := s.repo.GetSticker(ctx, stickerID)
	if err != nil {
		return Sticker{}, err
	}
	if !st.Available {
		return Sticker{}, errors.BadRequest("sticker is not available")
	}

	inLibrary, err := s.repo.IsInLibrary(ctx, actorID, st.PackID)
	if err != nil {
		return Sticker{}, errors.Internal("sticker library check failed", err)
	}
	if inLibrary {
		return st, nil
	}

	if channelID != uuid.Nil {
		p, err := s.repo.GetPack(ctx, st.PackID)
		if err != nil {
			return Sticker{}, err
		}
		if p.GuildID != nil {
			guildID, err := s.repo.GuildForChannel(ctx, channelID)
			if err == nil && guildID == *p.GuildID {
				return st, nil
			}
		}
	}
	return Sticker{}, errors.Forbidden("sticker pack is not in your library")
}

// dropBlob deletes a stored image, logging rather than returning a failure: the
// caller's outcome does not depend on the cleanup, and an orphaned file is a
// disk-space problem, not a correctness one.
func (s *Service) dropBlob(ctx context.Context, path string) {
	if s.blobs == nil || path == "" {
		return
	}
	if err := s.blobs.Delete(ctx, path); err != nil && s.logger != nil {
		s.logger.Warn("sticker blob delete failed", zap.String("path", path), zap.Error(err))
	}
}

// extensionFor maps a content type to the extension the stored blob carries. The
// extension is cosmetic — storage derives nothing from it — but the public URL
// is user-visible.
func extensionFor(contentType string) string {
	switch contentType {
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	default:
		return ".png"
	}
}
