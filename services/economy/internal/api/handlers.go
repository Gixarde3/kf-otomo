// Package api: the handler table.

package api

import "net/http"

// Handlers returns one handler per route in Routes(), keyed by route pattern. It is the only place
// a route is bound to a handler, so a route added to the table without a handler is a start-up
// failure in server.Run rather than a 404 nobody notices — and a handler added here without a
// route is caught by the same test that checks the table both ways.
func Handlers(d Deps) map[string]http.Handler {
	return map[string]http.Handler{
		// Player.
		http.MethodGet + " " + PlayerPrefix + "/wallet":           PlayerWallet(d),
		http.MethodGet + " " + PlayerPrefix + "/inventory":        PlayerInventory(d),
		http.MethodGet + " " + PlayerPrefix + "/shop":             PlayerShop(d),
		http.MethodPost + " " + PlayerPrefix + "/shop/purchase":   PlayerPurchase(d),
		http.MethodGet + " " + PlayerPrefix + "/gacha/pools":      PlayerPools(d),
		http.MethodPost + " " + PlayerPrefix + "/gacha/roll":      PlayerRoll(d),
		http.MethodGet + " " + PlayerPrefix + "/tasks":            PlayerTasks(d),
		http.MethodPost + " " + PlayerPrefix + "/tasks/claim":     PlayerClaim(d),
		http.MethodPost + " " + PlayerPrefix + "/match-reports":   PlayerMatchReports(d),
		http.MethodGet + " " + PlayerPrefix + "/entitlements":     PlayerEntitlements(d),
		http.MethodGet + " " + PlayerPrefix + "/gifts":            PlayerGifts(d),
		http.MethodPost + " " + PlayerPrefix + "/gifts/{id}/open": PlayerOpenGift(d),

		http.MethodGet + " " + PlayerPrefix + "/instances/rules":      PlayerInstanceRules(d),
		http.MethodPost + " " + PlayerPrefix + "/instances/upgrade":   PlayerInstanceUpgrade(d),
		http.MethodPost + " " + PlayerPrefix + "/instances/dismantle": PlayerInstanceDismantle(d),

		http.MethodGet + " " + PlayerPrefix + "/store/products":    PlayerStoreProducts(d),
		http.MethodPost + " " + PlayerPrefix + "/purchases/check":  PlayerPurchaseCheck(d),
		http.MethodPost + " " + PlayerPrefix + "/purchases/verify": PlayerPurchaseVerify(d),
		http.MethodGet + " " + PlayerPrefix + "/purchases":         PlayerPurchases(d),
		http.MethodGet + " " + PlayerPrefix + "/purchases/{id}":    PlayerPurchaseGet(d),
		http.MethodPost + " " + PlayerPrefix + "/checkouts":        PlayerCreateCheckout(d),
		http.MethodGet + " " + PlayerPrefix + "/checkouts/{id}":    PlayerCheckout(d),

		// Webhooks.
		http.MethodPost + " " + WebhookPrefix + "/apple":             WebhookApple(d),
		http.MethodPost + " " + WebhookPrefix + "/google":            WebhookGoogle(d),
		http.MethodPost + " " + WebhookPrefix + "/payments/{driver}": WebhookDriver(d),

		// Internal.
		http.MethodGet + " " + InternalPrefix + "/items/{id}":                          ReadItem(d),
		http.MethodPost + " " + InternalPrefix + "/experiment-facts":                   ReadExperimentFacts(d),
		http.MethodPost + " " + InternalPrefix + "/grants":                             Grants(d),
		http.MethodPost + " " + InternalPrefix + "/loot":                               Loot(d),
		http.MethodPost + " " + InternalPrefix + "/match-reports":                      MatchReports(d),
		http.MethodPost + " " + InternalPrefix + "/progress":                           Progress(d),
		http.MethodPost + " " + InternalPrefix + "/progress/gauge":                     GaugeValue(d),
		http.MethodPost + " " + InternalPrefix + "/facts":                              Facts(d),
		http.MethodPost + " " + InternalPrefix + "/matches":                            Matches(d),
		http.MethodPost + " " + InternalPrefix + "/consume":                            Consume(d),
		http.MethodPost + " " + InternalPrefix + "/items/attrs":                        ItemAttrs(d),
		http.MethodPost + " " + InternalPrefix + "/items/advance":                      ItemAdvance(d),
		http.MethodPost + " " + InternalPrefix + "/entitlements":                       CreateEntitlement(d),
		http.MethodGet + " " + InternalPrefix + "/entitlements":                        InternalEntitlements(d),
		http.MethodPost + " " + InternalPrefix + "/entitlements/{id}/claim":            ClaimEntitlement(d),
		http.MethodGet + " " + InternalPrefix + "/entitlements/{id}/early_claim":       EntitlementEarlyClaim(d),
		http.MethodGet + " " + InternalPrefix + "/players/{player_id}/items/{item_id}": Owns(d),
		http.MethodPost + " " + InternalPrefix + "/players/owned":                      OwnedBatch(d),
		http.MethodGet + " " + InternalPrefix + "/players/{player_id}/instances":       PlayerInstances(d),
		http.MethodGet + " " + InternalPrefix + "/subjects/{player_id}":                ExportSubject(d),
		http.MethodDelete + " " + InternalPrefix + "/subjects/{player_id}":             EraseSubject(d),

		// Staff.
		http.MethodGet + " " + AdminPrefix + "/players/{id}":                AdminPlayer(d),
		http.MethodGet + " " + AdminPrefix + "/players/{id}/ledger":         AdminLedger(d),
		http.MethodGet + " " + AdminPrefix + "/players/{id}/entitlements":   AdminEntitlements(d),
		http.MethodGet + " " + AdminPrefix + "/reconciliation":              AdminReconciliation(d),
		http.MethodPost + " " + AdminPrefix + "/grants":                     AdminGrant(d),
		http.MethodGet + " " + AdminPrefix + "/gift-options":                AdminGiftOptions(d),
		http.MethodGet + " " + AdminPrefix + "/gift-campaigns":              AdminGiftCampaigns(d),
		http.MethodGet + " " + AdminPrefix + "/gift-campaigns/{id}":         AdminGiftCampaign(d),
		http.MethodPost + " " + AdminPrefix + "/gift-campaigns":             AdminCreateGiftCampaign(d),
		http.MethodPost + " " + AdminPrefix + "/gift-campaigns/{id}/cancel": AdminCancelGiftCampaign(d),
		http.MethodGet + " " + AdminPrefix + "/players/{id}/purchases":      AdminPurchases(d),
		http.MethodPost + " " + AdminPrefix + "/purchases/{id}/refund":      AdminPurchaseRefund(d),
		http.MethodPost + " " + AdminPrefix + "/purchases/{id}/regrant":     AdminPurchaseRegrant(d),
		http.MethodGet + " " + AdminPrefix + "/hooks":                       AdminHooks(d),
		http.MethodGet + " " + AdminPrefix + "/hooks/runs":                  AdminHookRuns(d),
		http.MethodPut + " " + AdminPrefix + "/hooks/{name}/switch":         AdminHookSwitch(d),
		http.MethodPost + " " + AdminPrefix + "/replay":                     AdminReplay(d, false),
		http.MethodPost + " " + AdminPrefix + "/replay/summary":             AdminReplay(d, true),
	}
}
