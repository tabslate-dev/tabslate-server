package handler

import (
	"net/http"
	"time"

	"github.com/tabslate-dev/tabslate-server/billing"
	"github.com/tabslate-dev/tabslate-server/db"
	"github.com/tabslate-dev/tabslate-server/internal/middleware"
	"github.com/tabslate-dev/tabslate-server/internal/model"
	"github.com/tabslate-dev/tabslate-server/internal/pubsub"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type TagHandler struct {
	db      *db.DB
	hub     pubsub.Hub
	billing billing.Provider
}

func NewTagHandler(d *db.DB, hub pubsub.Hub, bp billing.Provider) *TagHandler {
	return &TagHandler{db: d, hub: hub, billing: bp}
}

// GET /tags
func (h *TagHandler) List(c *gin.Context) {
	ctx := c.Request.Context()
	userID := middleware.UserID(c)
	rows, err := h.db.Query(ctx, `SELECT id,user_id,name,COALESCE(color,''),seq,COALESCE(parent_id,'') FROM tags WHERE user_id=$1 AND deleted_at IS NULL`, userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list tags"})
		return
	}
	defer rows.Close()
	items := []model.Tag{}
	for rows.Next() {
		var tag model.Tag
		if err := rows.Scan(&tag.ID, &tag.UserID, &tag.Name, &tag.Color, &tag.Seq, &tag.ParentID); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list tags"})
			return
		}
		items = append(items, tag)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list tags"})
		return
	}
	c.JSON(http.StatusOK, items)
}

// POST /tags
func (h *TagHandler) Create(c *gin.Context) { h.write(c, true) }

// PUT /tags/:id
func (h *TagHandler) Update(c *gin.Context) { h.write(c, false) }

func (h *TagHandler) write(c *gin.Context, create bool) {
	ctx := c.Request.Context()
	userID := middleware.UserID(c)
	id := c.Param("id")
	var req model.TagRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tag request"})
		return
	}
	limit := -1
	if create {
		id = uuid.NewString()
		limits, err := h.billing.GetLimits(ctx, userID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "quota check failed"})
			return
		}
		limit = limits.MaxTags
	}
	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		respondSyncDatabaseError(c, "tag transaction begin", userID, []string{id}, err)
		return
	}
	defer tx.Rollback(ctx)
	// All graph writers share this user-sequence boundary before reading state.
	seq, err := incrementSeq(ctx, tx, userID)
	if err != nil {
		respondSyncDatabaseError(c, "tag sequence increment", userID, []string{id}, err)
		return
	}
	stored, _, err := loadOwnedTags(ctx, tx, userID)
	if err != nil {
		respondSyncDatabaseError(c, "tag graph query", userID, []string{id}, err)
		return
	}
	tag := model.Tag{ID: id, UserID: userID, Name: req.Name, Color: req.Color, ParentID: req.ParentID, Seq: seq}
	found := create
	count := 0
	for _, old := range stored {
		if old.DeletedAt != nil {
			continue
		}
		count++
		if old.ID == id {
			found = true
			if tag.ParentID == nil {
				tag.ParentID = old.ParentID
			}
		}
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "tag not found"})
		return
	}
	tag = explicitTagParent(tag)
	if rejected := validateTagHierarchy(stored, []model.Tag{tag}); len(rejected) > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid tag", "reason": "invalid_field", "field": rejected[0].Field})
		return
	}
	if create && limit != -1 && count >= limit {
		c.JSON(http.StatusForbidden, gin.H{"error": "tag limit reached", "code": "quota_exceeded"})
		return
	}
	now := time.Now().UnixMilli()
	if create {
		_, err = tx.Exec(ctx, `INSERT INTO tags(id,user_id,name,color,parent_id,seq,updated_at) VALUES($1,$2,$3,$4,NULLIF($5,''),$6,$7)`, id, userID, tag.Name, tag.Color, tagParent(tag), seq, now)
	} else {
		_, err = tx.Exec(ctx, `UPDATE tags SET name=$1,color=$2,parent_id=NULLIF($3,''),seq=$4,updated_at=$5 WHERE id=$6 AND user_id=$7 AND deleted_at IS NULL`, tag.Name, tag.Color, tagParent(tag), seq, now, id, userID)
	}
	if err != nil {
		respondSyncDatabaseError(c, "tag write", userID, []string{id}, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		respondSyncDatabaseError(c, "tag write commit", userID, []string{id}, err)
		return
	}
	h.hub.Broadcast(userID, seq)
	status := http.StatusOK
	if create {
		status = http.StatusCreated
	}
	c.JSON(status, tag)
}

// DELETE /tags/:id also promotes children for legacy REST callers.
func (h *TagHandler) Delete(c *gin.Context) {
	ctx := c.Request.Context()
	userID := middleware.UserID(c)
	id := c.Param("id")
	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		respondSyncDatabaseError(c, "tag delete begin", userID, []string{id}, err)
		return
	}
	defer tx.Rollback(ctx)
	seq, err := incrementSeq(ctx, tx, userID)
	if err != nil {
		respondSyncDatabaseError(c, "tag delete sequence", userID, []string{id}, err)
		return
	}
	tags, _, err := loadOwnedTags(ctx, tx, userID)
	if err != nil {
		respondSyncDatabaseError(c, "tag delete graph query", userID, []string{id}, err)
		return
	}
	found := false
	for _, tag := range tags {
		if tag.ID == id && tag.DeletedAt == nil {
			found = true
			break
		}
	}
	if !found {
		c.JSON(http.StatusNotFound, gin.H{"error": "tag not found"})
		return
	}
	now := time.Now().UnixMilli()
	for _, child := range promoteDeletedTagChildren(tags, id) {
		if _, err := tx.Exec(ctx, `UPDATE tags SET name=$1,parent_id=NULLIF($2,''),seq=$3,updated_at=$4 WHERE id=$5 AND user_id=$6 AND deleted_at IS NULL`, child.Name, tagParent(child), seq, now, child.ID, userID); err != nil {
			respondSyncDatabaseError(c, "tag child promotion", userID, []string{id, child.ID}, err)
			return
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE tags SET deleted_at=$1,seq=$2,updated_at=$1 WHERE id=$3 AND user_id=$4 AND deleted_at IS NULL`, now, seq, id, userID); err != nil {
		respondSyncDatabaseError(c, "tag delete", userID, []string{id}, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		respondSyncDatabaseError(c, "tag delete commit", userID, []string{id}, err)
		return
	}
	h.hub.Broadcast(userID, seq)
	c.Status(http.StatusNoContent)
}
