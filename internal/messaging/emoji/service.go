package emoji

import (
	"context"
	"fmt"
	"strings"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/storage"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const (
	// MaxEmojiSize caps an emoji upload.
	//
	// storage.MaxImageSize is 10MB, three orders of magnitude too large for an
	// image rendered at 32 pixels. The tighter bound is enforced here rather than
	// by lowering MaxImageSize, which would also shrink avatars and attachments.
	MaxEmojiSize = 256 * 1024

	// MaxStaticPerGuild / MaxAnimatedPerGuild cap a guild's palette. The two are
	// counted separately so a guild cannot spend its whole allowance on animated
	// emoji, which are the expensive ones to fetch and render.
	MaxStaticPerGuild   = 50
	MaxAnimatedPerGuild = 50
)

// allowedContentTypes is the set of image types an emoji may be, mapped to
// whether that type is treated as animated for the per-guild caps.
//
// image/jpeg is deliberately absent: emoji need transparency, and a JPEG one
// renders as a white box on every dark theme.
var allowedContentTypes = map[string]bool{
	"image/png":  false,
	"image/webp": false,
	"image/gif":  true,
}

// BlobStore is the subset of *storage.Storage this package uses. It is declared
// here rather than taking the concrete type so a test can supply an in-memory
// store without touching the filesystem.
type BlobStore interface {
	// Store writes data and returns where it landed.
	Store(ctx context.Context, data []byte, filename, contentType string) (*storage.FileInfo, error)
	// Delete removes a stored blob by its storage-relative path.
	Delete(ctx context.Context, path string) error
}

// Service is the custom-emoji business logic: upload, deletion, listing, the
// permission gates around them, and the send-time resolution of :name: into the
// stored reference form.
//
// blobs may be nil, in which case uploads fail with a clear error rather than
// panicking; every other operation still works. logger may be nil.
type Service struct {
	repo   *Repository
	blobs  BlobStore
	perms  perms.Checker
	logger *zap.Logger
}

// NewService assembles the emoji Service from its collaborators.
func NewService(repo *Repository, blobs BlobStore, pc perms.Checker, logger *zap.Logger) *Service {
	return &Service{repo: repo, blobs: blobs, perms: pc, logger: logger}
}

// Repo exposes the repository for callers that need the raw rows — the features
// aggregator's read paths and the message read path, which resolve stored
// references without going through a permission gate they have already passed.
func (s *Service) Repo() *Repository { return s.repo }

// checker returns the installed permission checker or an error.
//
// Like every other service in this system it fails closed: an unwired checker
// refuses to manage emoji rather than allowing anyone to.
func (s *Service) checker() (perms.Checker, error) {
	if s.perms == nil {
		return nil, errors.Internal("permission checker not configured", nil)
	}
	return s.perms, nil
}

// Create uploads an image and registers it as a guild emoji.
//
// Management is gated on MANAGE_EXPRESSIONS in the target guild. Instance-wide
// emoji (guild_id NULL in the schema) are deliberately not creatable through
// this path: Concord has no instance-administrator model to gate them on, so
// they are an operator-only concept seeded out of band. Accepting a zero guild
// id here would make every guild member an instance administrator.
func (s *Service) Create(ctx context.Context, actorID, guildID uuid.UUID, name, contentType string, data []byte) (Emoji, error) {
	if guildID == uuid.Nil {
		return Emoji{}, errors.BadRequest("guild_id is required")
	}
	pc, err := s.checker()
	if err != nil {
		return Emoji{}, err
	}
	if err := pc.RequireGuild(ctx, guildID, actorID, permissions.ManageExpressions); err != nil {
		return Emoji{}, err
	}

	name = strings.TrimSpace(name)
	if !ValidName(name) {
		return Emoji{}, errors.BadRequest(fmt.Sprintf(
			"emoji name must be %d-%d characters of [a-zA-Z0-9_]", MinNameLength, MaxNameLength))
	}

	animated, ok := allowedContentTypes[contentType]
	if !ok {
		return Emoji{}, errors.BadRequest("emoji must be image/png, image/webp or image/gif")
	}
	if len(data) == 0 {
		return Emoji{}, errors.BadRequest("emoji image is empty")
	}
	if len(data) > MaxEmojiSize {
		return Emoji{}, errors.BadRequest(fmt.Sprintf("emoji too large (max %d bytes)", MaxEmojiSize))
	}

	static, anim, err := s.repo.CountByGuild(ctx, &guildID)
	if err != nil {
		return Emoji{}, errors.Internal("count emojis failed", err)
	}
	if animated && anim >= MaxAnimatedPerGuild {
		return Emoji{}, errors.BadRequest(fmt.Sprintf("guild is at its animated emoji limit (%d)", MaxAnimatedPerGuild))
	}
	if !animated && static >= MaxStaticPerGuild {
		return Emoji{}, errors.BadRequest(fmt.Sprintf("guild is at its emoji limit (%d)", MaxStaticPerGuild))
	}

	if s.blobs == nil {
		return Emoji{}, errors.Internal("blob store not configured", nil)
	}
	info, err := s.blobs.Store(ctx, data, name+extensionFor(contentType), contentType)
	if err != nil {
		return Emoji{}, errors.BadRequest("store emoji image: " + err.Error())
	}

	e, err := s.repo.Insert(ctx, Emoji{
		GuildID: &guildID, Name: name,
		FileURL: info.URL, FilePath: info.Path, ContentType: contentType,
		Animated: animated, CreatorID: actorID,
	})
	if err != nil {
		// The blob is already written; drop it so a rejected name does not leak a
		// file. A failure to clean up is logged, not returned: the caller's error
		// is the name conflict, not the orphan.
		if delErr := s.blobs.Delete(ctx, info.Path); delErr != nil && s.logger != nil {
			s.logger.Warn("orphaned emoji blob", zap.String("path", info.Path), zap.Error(delErr))
		}
		return Emoji{}, err
	}
	return e, nil
}

// Delete removes a guild emoji and its stored image.
//
// Historical messages keep their <:name:uuid> references: the rows in
// message_custom_emojis cascade away, but the content is user data and is never
// rewritten. Clients fall back to rendering the literal :name:.
func (s *Service) Delete(ctx context.Context, actorID, emojiID uuid.UUID) error {
	e, err := s.repo.GetByID(ctx, emojiID)
	if err != nil {
		return err
	}
	if e.GuildID == nil {
		return errors.Forbidden("instance-wide emoji are managed out of band")
	}
	pc, err := s.checker()
	if err != nil {
		return err
	}
	if err := pc.RequireGuild(ctx, *e.GuildID, actorID, permissions.ManageExpressions); err != nil {
		return err
	}

	deleted, err := s.repo.Delete(ctx, emojiID)
	if err != nil {
		return err
	}
	if s.blobs != nil && deleted.FilePath != "" {
		if err := s.blobs.Delete(ctx, deleted.FilePath); err != nil && s.logger != nil {
			s.logger.Warn("emoji blob delete failed", zap.String("path", deleted.FilePath), zap.Error(err))
		}
	}
	return nil
}

// List returns a guild's emoji palette to a member of that guild.
//
// The gate is VIEW_CHANNEL rather than a bare membership check because a
// non-member resolves to zero bits, which makes this one call cover both "not in
// this guild" and "in it but locked out".
func (s *Service) List(ctx context.Context, actorID, guildID uuid.UUID) ([]Emoji, error) {
	if guildID == uuid.Nil {
		// The instance-wide palette is readable by anyone authenticated: it is
		// the same for every guild and hides nothing.
		return s.repo.ListByGuild(ctx, nil)
	}
	pc, err := s.checker()
	if err != nil {
		return nil, err
	}
	if err := pc.RequireGuild(ctx, guildID, actorID, permissions.ViewChannel); err != nil {
		return nil, err
	}
	return s.repo.ListByGuild(ctx, &guildID)
}

// ResolveForSend rewrites the :name: shortcodes in content into stored
// <:name:uuid> references and returns the ids used.
//
// Only the sending guild's own emoji and the instance-wide set resolve from a
// shortcode. Reaching another guild's palette by name is deliberately
// impossible: a name means different things in different guilds, so a shortcode
// that silently resolved cross-guild would render as something the author did
// not choose. Cross-guild use goes through an explicit id, in a reaction, gated
// on USE_EXTERNAL_EMOJI (see ValidateReaction).
//
// Unknown shortcodes are left as literal text — a message containing ":00:" or a
// Go map literal must survive untouched.
func (s *Service) ResolveForSend(ctx context.Context, guildID uuid.UUID, content string) (string, []uuid.UUID, error) {
	names := ScanShortcodes(content)
	if len(names) == 0 {
		// Still strip any resolved form the client typed by hand, so content can
		// never carry a reference this server did not mint.
		return StripResolved(content), nil, nil
	}

	found, err := s.repo.LookupNames(ctx, guildID, names)
	if err != nil {
		return content, nil, errors.Internal("emoji lookup failed", err)
	}

	out, ids := Resolve(content, func(name string) (uuid.UUID, bool) {
		e, ok := found[strings.ToLower(name)]
		if !ok {
			return uuid.Nil, false
		}
		return e.ID, true
	})
	return out, ids, nil
}

// ValidateReaction checks a reaction value and returns the canonical string to
// store.
//
// guildID is the guild the reacted-to message lives in and actorPerms the
// caller's already-resolved permissions in that channel, so this adds no
// permission query of its own.
//
// The rules for a custom reaction, in order: it must exist and be available; an
// instance-wide emoji is always usable; the message's own guild's emoji require
// nothing extra; anything else requires both USE_EXTERNAL_EMOJI and membership
// of the owning guild. Requiring membership as well as the permission is
// deliberate — the permission says "may use foreign emoji", not "may enumerate
// every guild's private palette".
func (s *Service) ValidateReaction(
	ctx context.Context,
	actorID, guildID uuid.UUID,
	actorPerms permissions.Bits,
	raw string,
) (string, error) {
	ref, err := Validate(raw)
	if err != nil {
		return "", errors.BadRequest(err.Error())
	}
	if !ref.IsCustom() {
		return ref.Raw, nil
	}

	e, err := s.repo.GetByID(ctx, ref.ID)
	if err != nil {
		return "", err
	}
	if !e.Available {
		return "", errors.BadRequest("emoji is not available")
	}
	if e.GuildID == nil || *e.GuildID == guildID {
		return ref.Raw, nil
	}

	if !actorPerms.Has(permissions.UseExternalEmoji) {
		return "", errors.Forbidden("missing permission: USE_EXTERNAL_EMOJI")
	}
	member, err := s.repo.IsGuildMember(ctx, *e.GuildID, actorID)
	if err != nil {
		return "", errors.Internal("emoji membership check failed", err)
	}
	if !member {
		return "", errors.Forbidden("emoji belongs to a guild you are not in")
	}
	return ref.Raw, nil
}

// extensionFor maps a content type to the file extension the stored blob should
// carry. Storage derives nothing from the extension, but the public URL is
// user-visible and a browser saving it should get a sensible filename.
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
