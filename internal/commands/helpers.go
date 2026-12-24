package commands

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"

	"github.com/nicolasacchi/sgx/internal/client"
)

// fetchList reads a list endpoint under the global paging flags: every page by
// default, or one page with --no-paginate or --page.
func fetchList(ctx context.Context, c *client.Client, path string, params url.Values) (*client.APIResponse, error) {
	return fetchPages(ctx, c, path, params, 0)
}

// fetchPages is fetchList with an upper bound on the pages, 0 for none.
func fetchPages(ctx context.Context, c *client.Client, path string, params url.Values, maxPages int) (*client.APIResponse, error) {
	query := url.Values{}
	for k, v := range params {
		query[k] = v
	}
	if limitFlag > 0 && !query.Has("limit") {
		query.Set("limit", strconv.Itoa(limitFlag))
	}
	if pageFlag > 0 {
		query.Set("page", strconv.Itoa(pageFlag))
	}
	if noPaginate || pageFlag > 0 {
		return c.Get(ctx, path, query)
	}
	return c.GetList(ctx, path, query, maxPages)
}

// notef writes a notice to stderr, so that stdout stays parseable.
func notef(format string, args ...any) {
	_, _ = fmt.Fprintf(os.Stderr, "note: "+format+"\n", args...)
}
