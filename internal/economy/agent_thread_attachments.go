package economy

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/talyvor/lens/internal/mediaclean"
	"github.com/talyvor/lens/internal/redact"
)

// agent_thread_attachments.go — B69.5: A PHOTO, A PDF OR A LINK IN AN OWNER'S MESSAGE TO AN AGENT.
//
// An owner's message (B68.2) carries at most ThreadAttachmentsMax attachments. A photo (JPEG, PNG, HEIC or WebP) or a
// PDF, up to ThreadAttachmentBytesMax, is uploaded first (UploadThreadAttachment): its type is read from its bytes,
// never from a name, and a photo is kept without its metadata (EXIF with its GPS position, XMP, comments;
// internal/mediaclean). The message that sends it names it (PostOwnerMessage); only the person who uploaded it can, and
// only once. An upload no message named within an hour is deleted by the next upload in that thread. A link is kept
// as text, http or https only, key-shaped strings cut, and Lens never fetches it. Everything is kept scoped to the
// workspace and the agent's thread; deleting the message deletes its attachments. The agent reads them only through
// its own MCP tool, get_message_attachment, on its own thread (ThreadAttachment).

// ThreadAttachmentsMax is the most attachments one message carries.
const ThreadAttachmentsMax = 4

// ThreadAttachmentBytesMax is the largest photo or PDF: 10 MB.
const ThreadAttachmentBytesMax = 10 << 20

// ThreadLinkMax is the longest link, in characters.
const ThreadLinkMax = 2048

// The kinds of attachment.
const (
	AttachmentPhoto = "photo"
	AttachmentPDF   = "pdf"
	AttachmentLink  = "link"
)

var (
	// ErrThreadAttachment is an attachment a message cannot carry: too many, a link that is not one, or an upload that
	// is not the sender's to send.
	ErrThreadAttachment = errors.New("economy: attachment")
	// ErrAttachmentTooBig is a photo or PDF over ThreadAttachmentBytesMax.
	ErrAttachmentTooBig = errors.New("economy: a photo or a PDF may be at most 10 MB")
	// ErrAttachmentType is a file that is not a photo or a PDF, read from its bytes, or a photo whose metadata could not
	// be removed.
	ErrAttachmentType = errors.New("economy: attachment type")
	// ErrAttachmentsWaiting is an upload while ThreadAttachmentsMax of the person's uploads wait to be sent.
	ErrAttachmentsWaiting = errors.New("economy: 4 attachments are waiting to be sent in this chat: send them, or wait an hour, before adding another")
	// ErrAttachmentNotFound is an attachment that is not in this thread's sent messages.
	ErrAttachmentNotFound = errors.New("economy: there is no such attachment in this chat")
)

// ThreadAttachment is one attachment of a message.
type ThreadAttachment struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`          // photo | pdf | link
	Type  string `json:"type"`          // image/jpeg, image/png, image/heic, image/webp, application/pdf or text/uri-list
	Bytes int    `json:"bytes"`         // the kept file's size, or the link's length
	URL   string `json:"url,omitempty"` // a link's text
}

// CleanThreadLink is link as it is kept: an http or https address with a host and no name or password in it, at most
// ThreadLinkMax characters, key-shaped strings cut. It is never fetched.
func CleanThreadLink(link string) (string, error) {
	link = strings.TrimSpace(link)
	bad := func(why string) (string, error) { return "", fmt.Errorf("%w: %s", ErrThreadAttachment, why) }
	if link == "" || !utf8.ValidString(link) || strings.IndexFunc(link, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return bad("a link is one web address, with no spaces")
	}
	if utf8.RuneCountInString(link) > ThreadLinkMax {
		return bad(fmt.Sprintf("a link may be at most %d characters", ThreadLinkMax))
	}
	u, err := url.Parse(link)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return bad("a link starts with https:// or http://")
	}
	if u.User != nil {
		return bad("a link with a name or password in it is not sent")
	}
	return redact.Secrets(link), nil
}

// UploadThreadAttachment keeps b, a photo or a PDF uploadedBy uploaded to the thread of workspaceID's agent agentID,
// until a message of theirs sends it: its type read from its bytes, a photo without its metadata.
func (s *DualTokenStore) UploadThreadAttachment(ctx context.Context, workspaceID, agentID, uploadedBy string, b []byte) (ThreadAttachment, error) {
	var a ThreadAttachment
	if len(b) > ThreadAttachmentBytesMax {
		return a, ErrAttachmentTooBig
	}
	if uploadedBy == "" {
		return a, fmt.Errorf("%w: an upload needs the person who uploaded it", ErrThreadAttachment)
	}
	typ, err := mediaclean.Sniff(b)
	if err != nil {
		return a, fmt.Errorf("%w: %s", ErrAttachmentType, err.Error())
	}
	if b, err = mediaclean.Clean(typ, b); err != nil {
		return a, fmt.Errorf("%w: %s", ErrAttachmentType, err.Error())
	}
	a.Kind, a.Type, a.Bytes = AttachmentPhoto, typ, len(b)
	if typ == mediaclean.PDF {
		a.Kind = AttachmentPDF
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return a, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := threadAgent(ctx, tx, workspaceID, agentID); err != nil {
		return a, err
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('agent_thread:' || $1 || ':' || $2, 0))`,
		workspaceID, agentID); err != nil {
		return a, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM agent_thread_attachments
		WHERE workspace_id = $1 AND agent_id = $2 AND message_id IS NULL AND created_at < now() - interval '1 hour'`, workspaceID, agentID); err != nil {
		return a, err
	}
	var waiting int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM agent_thread_attachments
		WHERE workspace_id = $1 AND agent_id = $2 AND message_id IS NULL AND uploaded_by = $3`, workspaceID, agentID, uploadedBy).Scan(&waiting); err != nil {
		return a, err
	}
	if waiting >= ThreadAttachmentsMax {
		return a, ErrAttachmentsWaiting
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO agent_thread_attachments (workspace_id, agent_id, uploaded_by, kind, content_type, bytes, data)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id`, workspaceID, agentID, uploadedBy, a.Kind, a.Type, a.Bytes, b).Scan(&id); err != nil {
		return a, err
	}
	a.ID = strconv.FormatInt(id, 10)
	return a, tx.Commit(ctx)
}

// PostOwnerMessage keeps the owner's (or a role's) message body, already cleaned (CleanThreadBody, or "" when it carries
// attachments), written by authorID in the thread of workspaceID's agent agentID, carrying the uploads authorID
// uploaded to this thread (UploadThreadAttachment's ids) and links, already cleaned (CleanThreadLink), in that order:
// at most ThreadAttachmentsMax in all.
func (s *DualTokenStore) PostOwnerMessage(ctx context.Context, workspaceID, agentID, authorID, body string, uploads, links []string) (ThreadMessage, error) {
	if n := len(uploads) + len(links); n > ThreadAttachmentsMax {
		return ThreadMessage{}, fmt.Errorf("%w: a message carries at most %d attachments, and this one has %d", ErrThreadAttachment, ThreadAttachmentsMax, n)
	}
	return s.postThreadMessageWith(ctx, workspaceID, agentID, ThreadOwner, authorID, body, true, uploads, links)
}

// attachToMessage names, in tx, the uploads and links as messageID's attachments, uploads first.
func attachToMessage(ctx context.Context, tx pgx.Tx, workspaceID, agentID, authorID string, messageID int64, uploads, links []string) ([]ThreadAttachment, error) {
	var out []ThreadAttachment
	for i, up := range uploads {
		a := ThreadAttachment{ID: up}
		id, perr := strconv.ParseInt(up, 10, 64)
		err := tx.QueryRow(ctx, `UPDATE agent_thread_attachments SET message_id = $5, position = $6
			WHERE id = $1 AND workspace_id = $2 AND agent_id = $3 AND uploaded_by = $4 AND message_id IS NULL AND kind <> 'link'
			RETURNING kind, content_type, bytes`, id, workspaceID, agentID, authorID, messageID, i+1).Scan(&a.Kind, &a.Type, &a.Bytes)
		if perr != nil || errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: attachment %q is not one you uploaded to this chat and have not sent yet", ErrThreadAttachment, up)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	for i, link := range links {
		a := ThreadAttachment{Kind: AttachmentLink, Type: "text/uri-list", Bytes: len(link), URL: link}
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO agent_thread_attachments (workspace_id, agent_id, message_id, position, uploaded_by, kind, content_type, bytes, url)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING id`, workspaceID, agentID, messageID, len(uploads)+i+1, authorID,
			a.Kind, a.Type, a.Bytes, link).Scan(&id); err != nil {
			return nil, err
		}
		a.ID = strconv.FormatInt(id, 10)
		out = append(out, a)
	}
	return out, nil
}

// threadAttachments are the attachments of messageIDs in the thread of workspaceID's agent agentID, by message, in
// their order; withURL false leaves a link's text out.
func (s *DualTokenStore) threadAttachments(ctx context.Context, workspaceID, agentID string, messageIDs []int64, withURL bool) (map[int64][]ThreadAttachment, error) {
	out := map[int64][]ThreadAttachment{}
	if len(messageIDs) == 0 {
		return out, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT message_id, id, kind, content_type, bytes, COALESCE(url, '') FROM agent_thread_attachments
		WHERE workspace_id = $1 AND agent_id = $2 AND message_id = ANY($3) ORDER BY message_id, position`, workspaceID, agentID, messageIDs)
	if err != nil {
		return nil, fmt.Errorf("economy: thread attachments: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var mid, id int64
		var a ThreadAttachment
		if err := rows.Scan(&mid, &id, &a.Kind, &a.Type, &a.Bytes, &a.URL); err != nil {
			return nil, err
		}
		a.ID = strconv.FormatInt(id, 10)
		if !withURL {
			a.URL = ""
		}
		out[mid] = append(out[mid], a)
	}
	return out, rows.Err()
}

// withAttachments fills each message's attachments.
func (s *DualTokenStore) withAttachments(ctx context.Context, workspaceID, agentID string, msgs []*ThreadMessage, withURL bool) error {
	ids := make([]int64, 0, len(msgs))
	for _, m := range msgs {
		if id, err := strconv.ParseInt(m.ID, 10, 64); err == nil {
			ids = append(ids, id)
		}
	}
	byMessage, err := s.threadAttachments(ctx, workspaceID, agentID, ids, withURL)
	if err != nil {
		return err
	}
	for _, m := range msgs {
		id, _ := strconv.ParseInt(m.ID, 10, 64)
		m.Attachments = byMessage[id]
	}
	return nil
}

// ThreadAttachment is attachment attachmentID of a sent message in the thread of workspaceID's agent agentID, with its
// kept bytes (nil for a link); ErrAttachmentNotFound for any other, an upload not yet sent included.
func (s *DualTokenStore) ThreadAttachment(ctx context.Context, workspaceID, agentID, attachmentID string) (ThreadAttachment, []byte, error) {
	a := ThreadAttachment{ID: attachmentID}
	id, err := strconv.ParseInt(attachmentID, 10, 64)
	if err != nil {
		return a, nil, ErrAttachmentNotFound
	}
	if err := threadAgent(ctx, s.pool, workspaceID, agentID); err != nil {
		return a, nil, err
	}
	var data []byte
	err = s.pool.QueryRow(ctx, `SELECT kind, content_type, bytes, COALESCE(url, ''), data FROM agent_thread_attachments
		WHERE id = $1 AND workspace_id = $2 AND agent_id = $3 AND message_id IS NOT NULL`, id, workspaceID, agentID).Scan(&a.Kind, &a.Type, &a.Bytes, &a.URL, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, nil, ErrAttachmentNotFound
	}
	return a, data, err
}
