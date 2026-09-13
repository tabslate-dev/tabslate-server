package middleware

import (
	"context"
	"log"
	"net/http"
	"strings"

	"github.com/TabSlate-dev/TabSlate-server/internal/auth"
	"github.com/TabSlate-dev/TabSlate-server/internal/authstate"
	"github.com/gin-gonic/gin"
)

const UserIDKey = "userID"
const IsVerifiedKey = "isVerified"

// Auth extracts and validates the Bearer JWT from the Authorization header.
// On success it sets `userID` (and `isVerified`) in the Gin context.
//
// It also consults state to reject tokens issued before the user's last
// logout/password-reset/account-deletion event, closing the window in which
// a stolen-but-still-unexpired access token would otherwise keep working
// after the user took one of those actions. Authorization state is required;
// a lookup failure denies the request rather than bypassing revocation.
type authStateReader interface {
	Get(ctx context.Context, userID string) (authstate.State, error)
}

func Auth(jwtSecret string, state authStateReader) gin.HandlerFunc {
	return func(c *gin.Context) {
		header := c.GetHeader("Authorization")
		if header == "" || !strings.HasPrefix(header, "Bearer ") {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing authorization header"})
			return
		}

		tokenStr := strings.TrimPrefix(header, "Bearer ")
		claims, err := auth.ParseAccessToken(tokenStr, jwtSecret)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid or expired token"})
			return
		}

		st, err := state.Get(c.Request.Context(), claims.UserID)
		if err != nil {
			log.Printf("middleware: authstate lookup for user %s: %v", claims.UserID, err)
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "authorization state unavailable"})
			return
		}
		issuedAt := claims.IssuedAtNanoseconds
		if issuedAt == 0 && claims.IssuedAt != nil {
			// Tokens issued before iat_ns was added retain second precision.
			issuedAt = claims.IssuedAt.UnixNano()
		}
		if issuedAt <= st.ValidAfter {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "session has been revoked, please sign in again"})
			return
		}
		if st.Suspended {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "account suspended"})
			return
		}

		c.Set(UserIDKey, claims.UserID)
		c.Set(IsVerifiedKey, st.IsVerified)
		c.Next()
	}
}

// RequireVerified rejects requests from accounts that have not completed
// email verification. Must run after Auth. Routes exempt from this gate
// (e.g. GET /auth/me, POST /auth/delete-account) let an unverified account
// check its status or remove itself without first proving email ownership.
func RequireVerified() gin.HandlerFunc {
	return func(c *gin.Context) {
		if verified, _ := c.Get(IsVerifiedKey); verified != true {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": "email verification required",
				"code":  "unverified",
			})
			return
		}
		c.Next()
	}
}

// UserID retrieves the authenticated user ID from the Gin context.
// Panics if called outside of the Auth middleware.
func UserID(c *gin.Context) string {
	return c.MustGet(UserIDKey).(string)
}
