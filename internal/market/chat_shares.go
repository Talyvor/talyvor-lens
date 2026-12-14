package market

// B68.62 — a listing shared in a chat (market_chat_shares, migration 2612141651c).
//
// A chat's messages are sealed and Lens cannot read them, so a listing goes into a chat as a reference Lens gave out,
// never as its words. Every app draws the card from Lens's record of the listing — its name, who built it, its price
// and its reviews — as the person looking may see it, so a message cannot make a card say what the listing does not.
// A reference Lens never gave out names nothing.
//
// Only an agent or a skill, public or unlisted, is shared. Resolving a reference hires, installs and pays nothing:
// hiring from the card is the marketplace's use, by the person or agent who presses it, under their own rules.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
)

// chatShareRef is the shape of a reference Lens gives out.
var chatShareRef = regexp.MustCompile(`^mls_[0-9a-f]{32}$`)

// chatShareKinds are the kinds of listing shared in a chat.
var chatShareKinds = map[string]bool{"agent": true, "skill": true}

// ChatCard is a shared listing as the apps draw it: Lens's record, never the message's words.
type ChatCard struct {
	Ref             string         `json:"ref"`
	ListingID       string         `json:"listing_id"`
	Kind            string         `json:"kind"` // agent | skill
	Title           string         `json:"title"`
	Description     string         `json:"description"`
	BuiltBy         ChatCardMaker  `json:"built_by"`
	PricePerUseULXC int64          `json:"price_per_use_ulxc"` // 0 is free
	Offers          []Offer        `json:"offers"`
	PriceNote       string         `json:"price_note,omitempty"`
	Reviews         ChatCardRating `json:"reviews"`
	SharedAt        time.Time      `json:"shared_at"`
}

// ChatCardMaker is who built the listing: its workspace, the workspace's name and whether it is a verified publisher.
type ChatCardMaker struct {
	WorkspaceID string `json:"workspace_id"`
	Name        string `json:"name"`
	Verified    bool   `json:"verified"`
}

// ChatCardRating is the reviews that count (Trust): how many and their average.
type ChatCardRating struct {
	Count   int     `json:"count"`
	Average float64 `json:"average"`
}

// ShareInChat gives sharedBy of workspaceID a reference to listingID to put in a chat, and the card it draws. The
// listing must be one workspaceID may see, an agent or a skill, and public or unlisted: ErrNotFound, or ErrInvalid.
func (s *Store) ShareInChat(ctx context.Context, workspaceID, sharedBy, listingID string) (ChatCard, error) {
	if sharedBy == "" {
		return ChatCard{}, invalid("who shares the listing is not known")
	}
	l, err := s.Get(ctx, workspaceID, listingID)
	if err != nil {
		return ChatCard{}, err
	}
	switch {
	case !chatShareKinds[l.Kind]:
		return ChatCard{}, invalid("only an agent or a skill is shared in a chat")
	case l.Visibility != "public" && l.Visibility != "unlisted":
		return ChatCard{}, invalid("only a public or unlisted listing is shared in a chat")
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ChatCard{}, fmt.Errorf("market: share in a chat: %w", err)
	}
	ref := "mls_" + hex.EncodeToString(b)
	if _, err := s.pool.Exec(ctx, `INSERT INTO market_chat_shares (ref, listing_id, workspace_id, shared_by) VALUES ($1, $2, $3, $4)`,
		ref, l.ID, workspaceID, sharedBy); err != nil {
		return ChatCard{}, fmt.Errorf("market: share in a chat: %w", err)
	}
	return s.ChatCard(ctx, workspaceID, ref)
}

// ChatCard is the card ref draws for viewer: ErrNotFound for a reference Lens never gave out, or a listing viewer may
// no longer see.
func (s *Store) ChatCard(ctx context.Context, viewer, ref string) (ChatCard, error) {
	if !chatShareRef.MatchString(ref) {
		return ChatCard{}, ErrNotFound
	}
	out := ChatCard{Ref: ref}
	err := s.pool.QueryRow(ctx, `SELECT listing_id, created_at FROM market_chat_shares WHERE ref = $1`, ref).Scan(&out.ListingID, &out.SharedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ChatCard{}, ErrNotFound
	}
	if err != nil {
		return ChatCard{}, fmt.Errorf("market: a shared listing: %w", err)
	}
	l, err := s.Get(ctx, viewer, out.ListingID)
	if err != nil {
		return ChatCard{}, err
	}
	trust, err := s.Trust(ctx, viewer, out.ListingID)
	if err != nil {
		return ChatCard{}, err
	}
	out.Kind, out.Title, out.Description = l.Kind, l.Title, l.Description
	out.PricePerUseULXC, out.Offers, out.PriceNote = l.PricePerUseULXC, l.Offers, l.PriceNote
	out.Reviews = ChatCardRating{Count: trust.Reviews.Count, Average: trust.Reviews.Average}
	out.BuiltBy = ChatCardMaker{WorkspaceID: l.WorkspaceID, Verified: trust.Publisher.Verified}
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT name FROM workspaces WHERE id = $1), '')`, l.WorkspaceID).Scan(&out.BuiltBy.Name); err != nil {
		return ChatCard{}, fmt.Errorf("market: a shared listing: %w", err)
	}
	return out, nil
}
