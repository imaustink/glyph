package main

import (
	"github.com/glyph/api/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// stores holds all instantiated data stores.
type stores struct {
	users        store.UserStore
	pages        store.PageStore
	tasks        store.TaskStore
	lanes        store.LaneStore
	templates    store.TemplateStore
	orgs         store.OrgStore
	shares       store.ShareStore
	oauthClients store.OAuthClientStore
	oauthCodes   store.OAuthCodeStore
	oauthTokens  store.OAuthTokenStore
	webhooks     store.WebhookStore
	handoffs     store.DesktopHandoffStore
	// collab notifies the collab service of out-of-editor changes (nil = off).
	collab store.CollabNotifier
}

// newStores creates all store instances from the database pool.
func newStores(pool *pgxpool.Pool) *stores {
	return &stores{
		users:        store.NewUserStore(pool),
		pages:        store.NewPageStore(pool),
		tasks:        store.NewTaskStore(pool),
		collab:       store.NewCollabNotifier(pool),
		lanes:        store.NewLaneStore(pool),
		templates:    store.NewTemplateStore(pool),
		orgs:         store.NewOrgStore(pool),
		shares:       store.NewShareStore(pool),
		oauthClients: store.NewOAuthClientStore(pool),
		oauthCodes:   store.NewOAuthCodeStore(pool),
		oauthTokens:  store.NewOAuthTokenStore(pool),
		webhooks:     store.NewWebhookStore(pool),
		handoffs:     store.NewDesktopHandoffStore(pool),
	}
}
