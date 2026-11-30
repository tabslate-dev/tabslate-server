package handler

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/tabslate-dev/tabslate-server/billing"
	"github.com/tabslate-dev/tabslate-server/db"
	"github.com/tabslate-dev/tabslate-server/internal/middleware"
	"github.com/tabslate-dev/tabslate-server/internal/model"
	"github.com/tabslate-dev/tabslate-server/internal/pubsub"
	"github.com/tabslate-dev/tabslate-server/internal/search"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type BookmarkHandler struct {
	db      *db.DB
	search  *search.Client
	hub     pubsub.Hub
	billing billing.Provider
}

func NewBookmarkHandler(d *db.DB, sc *search.Client, hub pubsub.Hub, bp billing.Provider) *BookmarkHandler {
	return &BookmarkHandler{db: d, search: sc, hub: hub, billing: bp}
}

// GET /bookmarks?collection_id=&favorite=&archived=&trashed=
func (h *BookmarkHandler) List(c *gin.Context) {
	ctx := c.Request.Context()
	userID := middleware.UserID(c)

	query := `SELECT b.id, b.user_id, b.collection_id, b.title, b.url, b.favicon_url, b.description,
	                 b.is_favorite, b.is_archived, b.is_trashed, b.position, b.seq, b.created_at, b.updated_at,
	                 b.notes, b.edited_at, b.image_url
	            FROM bookmarks b
	            JOIN collections c ON c.id = b.collection_id AND c.user_id = b.user_id
	            JOIN workspaces w ON w.id = c.workspace_id AND w.user_id = c.user_id
	            WHERE b.user_id=$1 AND b.deleted_at IS NULL
	              AND c.deleted_at IS NULL AND c.is_deleted=0 AND w.is_deleted=0`
	args := []any{userID}
	n := 2

	if cid := c.Query("collection_id"); cid != "" {
		query += fmt.Sprintf(" AND b.collection_id=$%d", n)
		args = append(args, cid)
		n++
	}
	if c.Query("favorite") == "true" {
		query += " AND b.is_favorite=true"
	}
	if c.Query("archived") == "true" {
		query += " AND b.is_archived=true"
	}
	if c.Query("trashed") == "true" {
		query += " AND b.is_trashed > 0"
	} else {
		query += " AND b.is_trashed = 0"
	}
	query += " ORDER BY b.position ASC"

	rows, err := h.db.Query(ctx, query, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list bookmarks"})
		return
	}
	defer rows.Close()

	items := []model.Bookmark{}
	for rows.Next() {
		var b model.Bookmark
		if err := rows.Scan(&b.ID, &b.UserID, &b.CollectionID, &b.Title, &b.URL,
			&b.FaviconURL, &b.Description, &b.IsFavorite, &b.IsArchived,
			&b.IsTrashed, &b.Position, &b.Seq, &b.CreatedAt, &b.UpdatedAt, &b.Notes, &b.EditedAt, &b.ImageURL); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list bookmarks"})
			return
		}
		items = append(items, b)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list bookmarks"})
		return
	}
	c.JSON(http.StatusOK, items)
}

// POST /bookmarks
func (h *BookmarkHandler) Create(c *gin.Context) {
	ctx := c.Request.Context()
	userID := middleware.UserID(c)

	limits, err := h.billing.GetLimits(ctx, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "quota check failed"})
		return
	}

	var req model.BookmarkRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	imageURL := derefStr(req.ImageURL)
	if imageURL != "" && !model.ValidBookmarkImageURL(imageURL) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid image_url"})
		return
	}

	id := uuid.NewString()
	now := time.Now().UnixMilli()
	notes := derefStr(req.Notes)

	// See the analogous comment in workspaces.go Create: Serializable
	// isolation plus checking quota inside this same transaction (instead
	// of before it) closes the race where two concurrent creates both
	// observe a below-limit count before either commits.
	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "tx begin failed"})
		return
	}
	defer tx.Rollback(ctx)

	if limits.MaxBookmarks != -1 {
		var count int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM bookmarks WHERE user_id = $1 AND is_trashed < 2`, userID).Scan(&count); err != nil {
			respondSyncDatabaseError(c, "bookmark quota check", userID, []string{id}, err)
			return
		}
		if count >= limits.MaxBookmarks {
			c.JSON(http.StatusForbidden, gin.H{"error": "bookmark limit reached", "code": "quota_exceeded"})
			return
		}
	}

	seq, err := incrementSeq(ctx, tx, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "seq increment failed"})
		return
	}

	// A nil/empty collection_id means "uncategorized" — there is no parent to
	// validate, so it bypasses the collection/workspace join entirely rather
	// than joining against a NULL id (which always matches zero rows and
	// would wrongly report "collection not found").
	var rowsAffected int64
	if req.CollectionID == nil || *req.CollectionID == "" {
		tag, execErr := tx.Exec(ctx,
			`INSERT INTO bookmarks (id, user_id, collection_id, title, url, favicon_url,
			  description, is_favorite, is_archived, is_trashed, position, seq, created_at, updated_at, notes, edited_at, image_url)
			 VALUES ($1,$2,NULL,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$12,$13,$12,$14)`,
			id, userID, req.Title, req.URL, req.FaviconURL,
			req.Description, req.IsFavorite, req.IsArchived, boolToInt(req.IsTrashed), req.Position, seq, now, notes, imageURL,
		)
		if execErr != nil {
			respondSyncDatabaseError(c, "bookmark insert", userID, []string{id}, execErr)
			return
		}
		rowsAffected = tag.RowsAffected()
	} else {
		tag, execErr := tx.Exec(ctx,
			`INSERT INTO bookmarks (id, user_id, collection_id, title, url, favicon_url,
			  description, is_favorite, is_archived, is_trashed, position, seq, created_at, updated_at, notes, edited_at, image_url)
			 SELECT $1,$2,c.id,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$13,$14,$13,$15
			 FROM collections c
			 JOIN workspaces w ON w.id=c.workspace_id AND w.user_id=c.user_id
			 WHERE c.id=$3 AND c.user_id=$2 AND c.deleted_at IS NULL AND c.is_deleted=0 AND w.is_deleted=0`,
			id, userID, req.CollectionID, req.Title, req.URL, req.FaviconURL,
			req.Description, req.IsFavorite, req.IsArchived, boolToInt(req.IsTrashed), req.Position, seq, now, notes, imageURL,
		)
		if execErr != nil {
			respondSyncDatabaseError(c, "bookmark insert", userID, []string{id}, execErr)
			return
		}
		rowsAffected = tag.RowsAffected()
	}
	if rowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "collection not found"})
		return
	}

	if err := tx.Commit(ctx); err != nil {
		respondSyncDatabaseError(c, "bookmark create commit", userID, []string{id}, err)
		return
	}

	h.hub.Broadcast(userID, seq)
	if !req.IsTrashed {
		h.search.UpsertBookmark(search.BookmarkDoc{
			ID:           id,
			UserID:       userID,
			Title:        req.Title,
			URL:          req.URL,
			Description:  req.Description,
			Notes:        notes,
			CollectionID: derefStr(req.CollectionID),
			IsArchived:   req.IsArchived,
		})
	}
	c.JSON(http.StatusCreated, model.Bookmark{
		ID: id, UserID: userID, CollectionID: req.CollectionID,
		Title: req.Title, URL: req.URL, FaviconURL: req.FaviconURL,
		Description: req.Description, IsFavorite: req.IsFavorite,
		IsArchived: req.IsArchived, IsTrashed: boolToInt(req.IsTrashed),
		Position: req.Position, Seq: seq, CreatedAt: now, UpdatedAt: now,
		Notes: &notes, EditedAt: &now, ImageURL: &imageURL,
	})
}

// PUT /bookmarks/:id
func (h *BookmarkHandler) Update(c *gin.Context) {
	ctx := c.Request.Context()
	userID := middleware.UserID(c)
	id := c.Param("id")

	var req model.BookmarkRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if req.ImageURL != nil && *req.ImageURL != "" && !model.ValidBookmarkImageURL(*req.ImageURL) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid image_url"})
		return
	}

	now := time.Now().UnixMilli()

	tx, err := h.db.Begin(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "tx begin failed"})
		return
	}
	defer tx.Rollback(ctx)

	seq, err := incrementSeq(ctx, tx, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "seq increment failed"})
		return
	}

	// Absent notes and image_url keep the stored values; the search document uses the stored notes.
	var storedNotes string
	err = tx.QueryRow(ctx,
		`UPDATE bookmarks b
		 SET collection_id=$1, title=$2, url=$3, favicon_url=$4, description=$5,
		     is_favorite=$6, is_archived=$7, is_trashed=$8, position=$9, seq=$10, updated_at=$11,
		     notes=COALESCE($14::text, b.notes), edited_at=$11, image_url=COALESCE($15::text, b.image_url)
		 FROM collections current_c
		 JOIN workspaces current_w ON current_w.id=current_c.workspace_id AND current_w.user_id=current_c.user_id,
		 collections target_c
		 JOIN workspaces target_w ON target_w.id=target_c.workspace_id AND target_w.user_id=target_c.user_id
		 WHERE b.id=$12 AND b.user_id=$13 AND b.deleted_at IS NULL
		   AND current_c.id=b.collection_id AND current_c.user_id=b.user_id
		   AND current_c.deleted_at IS NULL AND current_c.is_deleted=0 AND current_w.is_deleted=0
		   AND target_c.id=$1 AND target_c.user_id=b.user_id
		   AND target_c.deleted_at IS NULL AND target_c.is_deleted=0 AND target_w.is_deleted=0
		 RETURNING b.notes`,
		req.CollectionID, req.Title, req.URL, req.FaviconURL, req.Description,
		req.IsFavorite, req.IsArchived, boolToInt(req.IsTrashed), req.Position, seq, now, id, userID, req.Notes, req.ImageURL,
	).Scan(&storedNotes)
	if errors.Is(err, pgx.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "bookmark not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update bookmark"})
		return
	}

	if err := tx.Commit(ctx); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "commit failed"})
		return
	}

	h.hub.Broadcast(userID, seq)
	if req.IsTrashed {
		h.search.DeleteBookmark(id)
	} else {
		h.search.UpsertBookmark(search.BookmarkDoc{
			ID:           id,
			UserID:       userID,
			Title:        req.Title,
			URL:          req.URL,
			Description:  req.Description,
			Notes:        storedNotes,
			CollectionID: derefStr(req.CollectionID),
			IsArchived:   req.IsArchived,
		})
	}
	c.JSON(http.StatusOK, gin.H{"id": id, "seq": seq, "updated_at": now})
}

// DELETE /bookmarks/:id  →  soft-delete
func (h *BookmarkHandler) Delete(c *gin.Context) {
	ctx := c.Request.Context()
	userID := middleware.UserID(c)
	id := c.Param("id")
	now := time.Now().UnixMilli()

	tx, err := h.db.Begin(ctx)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "tx begin failed"})
		return
	}
	defer tx.Rollback(ctx)

	seq, err := incrementSeq(ctx, tx, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "seq increment failed"})
		return
	}

	tag, err := tx.Exec(ctx,
		`UPDATE bookmarks b SET deleted_at=$1, seq=$2, updated_at=$1
		 FROM collections c
		 JOIN workspaces w ON w.id=c.workspace_id AND w.user_id=c.user_id
		 WHERE b.id=$3 AND b.user_id=$4 AND b.deleted_at IS NULL
		   AND c.id=b.collection_id AND c.user_id=b.user_id
		   AND c.deleted_at IS NULL AND c.is_deleted=0 AND w.is_deleted=0`,
		now, seq, id, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete bookmark"})
		return
	}
	if tag.RowsAffected() == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "bookmark not found"})
		return
	}

	if err := tx.Commit(ctx); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "commit failed"})
		return
	}

	h.hub.Broadcast(userID, seq)
	h.search.DeleteBookmark(id)
	c.Status(http.StatusNoContent)
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
