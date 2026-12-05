package middleware

import (
	"github.com/gin-gonic/gin"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// UsageAttributionMiddleware records the usage tag and agent headers in the request
// context and strips X-Usage-Tag, valid or not, before any handler can forward it.
func UsageAttributionMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if req := c.Request; req != nil && req.Header != nil {
			attribution := coreusage.AttributionFromHeaders(req.Header)
			coreusage.StripUsageTag(req.Header)
			if attribution != (coreusage.Attribution{}) {
				c.Request = req.WithContext(coreusage.WithAttribution(req.Context(), attribution))
			}
		}
		c.Next()
	}
}
