package management

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usageledger"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

const (
	usageRequestsDefaultLimit = 500
	usageRequestsMaxLimit     = 1000
)

// GetUsageRequestsV8 pages through the request ledger without consuming it.
func (h *Handler) GetUsageRequestsV8(c *gin.Context) {
	store, enabled := usageledger.State()
	if !enabled {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_ledger_disabled"})
		return
	}
	after, limit, tagPrefix, ok := parseUsageRequestsQuery(c.Request.URL.RawQuery)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_query"})
		return
	}
	page, errQuery := queryLedger(store, after, limit, tagPrefix)
	if errors.Is(errQuery, usageledger.ErrClosed) {
		// A reload closed the store mid-request; answer from the new configuration.
		if store, enabled = usageledger.State(); !enabled {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_ledger_disabled"})
			return
		}
		page, errQuery = queryLedger(store, after, limit, tagPrefix)
	}
	if errQuery != nil {
		log.WithError(errQuery).Error("usage ledger: query failed")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request_ledger_unavailable"})
		return
	}
	c.JSON(http.StatusOK, page)
}

var errLedgerUnavailable = errors.New("usage ledger: store unavailable")

func queryLedger(store *usageledger.Store, after uint64, limit int, tagPrefix string) (usageledger.Page, error) {
	if store == nil {
		return usageledger.Page{}, errLedgerUnavailable
	}
	return store.Query(after, limit, tagPrefix)
}

// parseUsageRequestsQuery validates after, limit and tag_prefix; each may appear at
// most once, and a query that does not decode cleanly is rejected as a whole.
func parseUsageRequestsQuery(rawQuery string) (after uint64, limit int, tagPrefix string, ok bool) {
	query, errParse := url.ParseQuery(rawQuery)
	if errParse != nil {
		return 0, 0, "", false
	}
	limit = usageRequestsDefaultLimit
	for _, name := range []string{"after", "limit", "tag_prefix"} {
		values, present := query[name]
		if !present {
			continue
		}
		if len(values) != 1 {
			return 0, 0, "", false
		}
		value := values[0]
		switch name {
		case "after":
			parsed, errParse := strconv.ParseUint(value, 10, 64)
			if errParse != nil {
				return 0, 0, "", false
			}
			after = parsed
		case "limit":
			parsed, errParse := strconv.Atoi(value)
			if errParse != nil || parsed < 1 || parsed > usageRequestsMaxLimit || value[0] == '+' {
				return 0, 0, "", false
			}
			limit = parsed
		case "tag_prefix":
			if !coreusage.ValidAttributionValue(value) {
				return 0, 0, "", false
			}
			tagPrefix = value
		}
	}
	return after, limit, tagPrefix, true
}
