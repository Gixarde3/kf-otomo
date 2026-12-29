// Store purchases and web payments (design/47): the player routes, the store and processor
// webhooks, and the staff routes.

package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/payments"
	"github.com/otomo-live/otomo/services/economy/internal/purchases"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// maxWebhookBytes bounds a webhook delivery. An App Store notification carries two signed values
// with their certificate chains; a processor's event is smaller.
const maxWebhookBytes = 256 << 10

// purchaseListLimit is how many purchases a list answers.
const purchaseListLimit = 100

// purchaseView is a purchase as the player and staff routes report it.
type purchaseView struct {
	ID             string                  `json:"id"`
	Store          string                  `json:"store"`
	TransactionID  string                  `json:"transaction_id"`
	OriginalID     string                  `json:"original_id"`
	ProductID      string                  `json:"product_id"`
	StoreProductID string                  `json:"store_product_id"`
	Quantity       int64                   `json:"quantity"`
	State          string                  `json:"state"`
	HeldReason     string                  `json:"held_reason"`
	Environment    string                  `json:"environment"`
	PriceMicros    int64                   `json:"price_micros"`
	PriceCurrency  string                  `json:"price_currency"`
	Value          int64                   `json:"value"`
	RefundPolicy   string                  `json:"refund_policy"`
	Review         bool                    `json:"review"`
	PurchasedAt    string                  `json:"purchased_at"`
	CreatedAt      string                  `json:"created_at"`
	UpdatedAt      string                  `json:"updated_at"`
	Granted        store.PurchaseGrant     `json:"granted"`
	Reversal       *store.PurchaseReversal `json:"reversal"`
}

func viewPurchase(p store.StorePurchase) purchaseView {
	g := p.Granted
	if g.Currencies == nil {
		g.Currencies = []store.CurrencyAmount{}
	}
	if g.Items == nil {
		g.Items = []store.ItemAmount{}
	}
	return purchaseView{
		ID: p.ID.String(), Store: p.Store, TransactionID: p.TransactionID, OriginalID: p.OriginalID,
		ProductID: p.ProductID, StoreProductID: p.StoreProductID, Quantity: p.Quantity, State: p.State,
		HeldReason: p.HeldReason, Environment: p.Environment, PriceMicros: p.PriceMicros, PriceCurrency: p.PriceCurrency,
		Value: p.Value, RefundPolicy: p.RefundPolicy, Review: p.Review,
		PurchasedAt: stamp(p.PurchasedAt), CreatedAt: stamp(p.CreatedAt), UpdatedAt: stamp(p.UpdatedAt),
		Granted: g, Reversal: p.Reversal,
	}
}

// purchaseEventView is one event of a purchase on the staff read.
type purchaseEventView struct {
	ID        string          `json:"id"`
	Kind      string          `json:"kind"`
	Actor     string          `json:"actor"`
	Reason    string          `json:"reason"`
	Detail    json.RawMessage `json:"detail"`
	CreatedAt string          `json:"created_at"`
}

// staffPurchaseView is a purchase with its player and its history.
type staffPurchaseView struct {
	purchaseView
	PlayerID string              `json:"player_id"`
	Events   []purchaseEventView `json:"events"`
}

func viewStaffPurchase(p store.StorePurchase, events []store.PurchaseEvent) staffPurchaseView {
	out := staffPurchaseView{purchaseView: viewPurchase(p), PlayerID: p.PlayerID.String(), Events: []purchaseEventView{}}
	for _, e := range events {
		detail := e.Detail
		if len(detail) == 0 {
			detail = json.RawMessage(`{}`)
		}
		out.Events = append(out.Events, purchaseEventView{ID: e.ID.String(), Kind: e.Kind, Actor: e.Actor, Reason: e.Reason,
			Detail: detail, CreatedAt: stamp(e.CreatedAt)})
	}
	return out
}

// refusePurchase maps the purchase errors to their codes, and everything else to refuse's.
func (d Deps) refusePurchase(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, purchases.ErrStoreNotConfigured):
		WriteError(w, r, http.StatusNotFound, "store_not_configured", "this deployment does not verify purchases from that store")
	case errors.Is(err, purchases.ErrDriverNotConfigured):
		WriteError(w, r, http.StatusNotFound, "payment_driver_not_configured", "this deployment has no such web payment driver")
	case errors.Is(err, purchases.ErrDriverRequired):
		WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, store.ErrUnknownStoreProduct):
		WriteError(w, r, http.StatusNotFound, "unknown_store_product", "that product is not mapped in "+rules.NamespaceStoreProducts)
	case errors.Is(err, payments.ErrInvalidReceipt):
		WriteError(w, r, http.StatusUnprocessableEntity, "invalid_receipt", err.Error())
	case errors.Is(err, store.ErrPurchaseOwnedByOther):
		WriteError(w, r, http.StatusConflict, "purchase_owned_by_other", "this store transaction belongs to another player")
	case errors.Is(err, purchases.ErrPurchaseNotCompleted):
		WriteError(w, r, http.StatusConflict, "purchase_not_completed", err.Error())
	case errors.Is(err, purchases.ErrPurchaseRevoked):
		WriteError(w, r, http.StatusConflict, "purchase_revoked", err.Error())
	case errors.Is(err, store.ErrPurchaseNotFound), errors.Is(err, payments.ErrNotFound):
		WriteError(w, r, http.StatusNotFound, "purchase_not_found", "no such purchase")
	case errors.Is(err, payments.ErrStoreUnavailable):
		WriteError(w, r, http.StatusServiceUnavailable, "store_unavailable", "the store could not be asked; nothing was recorded; retry")
	default:
		d.refuse(w, r, err)
	}
}

func playerOf(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id := auth.IdentityFrom(r.Context())
	if id == nil || id.Subject == uuid.Nil() {
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		return uuid.Nil(), false
	}
	return id.Subject, true
}

func (d Deps) purchasesOr404(w http.ResponseWriter, r *http.Request) bool {
	if d.Purchases == nil {
		WriteError(w, r, http.StatusNotFound, "store_not_configured", "this deployment does not take purchases")
		return false
	}
	return true
}

type storeProductView struct {
	ID     string            `json:"id"`
	Kind   string            `json:"kind"`
	Stores map[string]string `json:"stores"`
	Grants []rules.Granted   `json:"grants"`
}

// PlayerStoreProducts answers GET /api/player/economy/store/products: what can be bought, under
// which product id in each store, and which stores and web drivers this deployment takes.
func PlayerStoreProducts(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		out := struct {
			Products   []storeProductView `json:"products"`
			Stores     []string           `json:"stores"`
			WebDrivers []string           `json:"web_drivers"`
		}{Products: []storeProductView{}, Stores: []string{}, WebDrivers: []string{}}
		if d.Purchases != nil {
			for _, p := range d.Purchases.Products() {
				out.Products = append(out.Products, storeProductView{ID: p.ID, Kind: p.Kind, Stores: p.Stores, Grants: p.Grants})
			}
			out.Stores = d.Purchases.Stores()
			out.WebDrivers = d.Purchases.Drivers()
		}
		writeJSON(w, out)
	}
}

// PlayerPurchaseCheck answers POST /api/player/economy/purchases/check: may the caller start a
// purchase of this product now. A game asks before it opens the store's purchase sheet, because a
// purchase the economy will not grant is one the player should not be charged for.
func PlayerPurchaseCheck(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, ok := playerOf(w, r)
		if !ok || !d.purchasesOr404(w, r) {
			return
		}
		var body struct {
			ProductID string `json:"product_id"`
		}
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid check request: "+err.Error())
			return
		}
		if body.ProductID == "" {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "product_id is required")
			return
		}
		res, err := d.Purchases.Check(r.Context(), playerID, body.ProductID)
		if err != nil {
			d.refusePurchase(w, r, err)
			return
		}
		writeJSON(w, struct {
			ProductID string `json:"product_id"`
			Allowed   bool   `json:"allowed"`
			Value     int64  `json:"value"`
			Remaining *int64 `json:"remaining"`
		}{res.ProductID, res.Allowed, res.Value, res.Remaining})
	}
}

// verifyBody is a store transaction submitted by the client.
type verifyBody struct {
	Store             string `json:"store"`
	SignedTransaction string `json:"signed_transaction"`
	ProductID         string `json:"product_id"`
	PurchaseToken     string `json:"purchase_token"`
	Subscription      bool   `json:"subscription"`
}

type verifyResponse struct {
	Replayed bool              `json:"replayed"`
	Purchase purchaseView      `json:"purchase"`
	Balances []ledger.Balance  `json:"balances"`
	Items    []ledger.ItemMove `json:"items"`
}

// PlayerPurchaseVerify answers POST /api/player/economy/purchases/verify: the store verifies the
// transaction, the economy records it against the caller (once per store transaction, whoever
// submits it) and grants the product.
func PlayerPurchaseVerify(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, ok := playerOf(w, r)
		if !ok || !d.purchasesOr404(w, r) {
			return
		}
		var body verifyBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid verify request: "+err.Error())
			return
		}
		switch body.Store {
		case payments.StoreApple:
			if body.SignedTransaction == "" {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "signed_transaction is required for the apple store")
				return
			}
		case payments.StoreGoogle:
			if body.ProductID == "" || body.PurchaseToken == "" {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "product_id and purchase_token are required for the google store")
				return
			}
		default:
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "store must be apple or google")
			return
		}
		res, err := d.Purchases.Verify(r.Context(), playerID, purchases.VerifyInput{
			Store: body.Store, SignedTransaction: body.SignedTransaction, ProductID: body.ProductID,
			PurchaseToken: body.PurchaseToken, Subscription: body.Subscription,
		})
		if err != nil {
			d.refusePurchase(w, r, err)
			return
		}
		out := verifyResponse{Replayed: res.Replayed, Purchase: viewPurchase(res.Purchase), Balances: res.Balances, Items: res.Items}
		if out.Balances == nil {
			out.Balances = []ledger.Balance{}
		}
		if out.Items == nil {
			out.Items = []ledger.ItemMove{}
		}
		writeJSON(w, out)
	}
}

// PlayerPurchases answers GET /api/player/economy/purchases: the caller's purchases, newest first.
func PlayerPurchases(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, ok := playerOf(w, r)
		if !ok {
			return
		}
		out := []purchaseView{}
		if d.Purchases != nil {
			list, err := d.Purchases.Purchases(r.Context(), playerID, purchaseListLimit)
			if err != nil {
				d.refusePurchase(w, r, err)
				return
			}
			for _, p := range list {
				out = append(out, viewPurchase(p))
			}
		}
		writeJSON(w, map[string]any{"purchases": out})
	}
}

// PlayerPurchaseGet answers GET /api/player/economy/purchases/{id}: one of the caller's purchases.
func PlayerPurchaseGet(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, ok := playerOf(w, r)
		if !ok {
			return
		}
		id, ok := pathUUID(w, r, "id")
		if !ok || !d.purchasesOr404(w, r) {
			return
		}
		p, err := d.Purchases.Purchase(r.Context(), playerID, id)
		if err != nil {
			d.refusePurchase(w, r, err)
			return
		}
		writeJSON(w, viewPurchase(p))
	}
}

type checkoutView struct {
	CheckoutID string  `json:"checkout_id"`
	Driver     string  `json:"driver"`
	ProductID  string  `json:"product_id"`
	URL        string  `json:"url"`
	State      string  `json:"state"`
	PurchaseID *string `json:"purchase_id"`
	CreatedAt  string  `json:"created_at"`
}

func viewCheckout(c store.Checkout) checkoutView {
	v := checkoutView{CheckoutID: c.ID.String(), Driver: c.Driver, ProductID: c.ProductID, URL: c.URL, State: c.State, CreatedAt: stamp(c.CreatedAt)}
	if c.PurchaseID != nil {
		s := c.PurchaseID.String()
		v.PurchaseID = &s
	}
	return v
}

// PlayerCreateCheckout answers POST /api/player/economy/checkouts: a hosted web checkout for one
// product. The game opens the answer's url; the purchase is granted when the processor reports the
// payment, and GET /checkouts/{id} says when that has happened.
func PlayerCreateCheckout(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, ok := playerOf(w, r)
		if !ok {
			return
		}
		if d.Purchases == nil {
			WriteError(w, r, http.StatusNotFound, "payment_driver_not_configured", "this deployment takes no web payments")
			return
		}
		var body struct {
			ProductID string `json:"product_id"`
			Driver    string `json:"driver"`
		}
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid checkout request: "+err.Error())
			return
		}
		if body.ProductID == "" {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "product_id is required")
			return
		}
		c, err := d.Purchases.CreateCheckout(r.Context(), playerID, body.ProductID, body.Driver)
		if err != nil {
			if errors.Is(err, payments.ErrStoreUnavailable) {
				WriteError(w, r, http.StatusServiceUnavailable, "payment_unavailable", "the payment processor could not be asked; retry")
				return
			}
			d.refusePurchase(w, r, err)
			return
		}
		writeJSON(w, viewCheckout(c))
	}
}

// PlayerCheckout answers GET /api/player/economy/checkouts/{id}.
func PlayerCheckout(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, ok := playerOf(w, r)
		if !ok {
			return
		}
		id, ok := pathUUID(w, r, "id")
		if !ok {
			return
		}
		if d.Purchases == nil {
			WriteError(w, r, http.StatusNotFound, "checkout_not_found", "no such checkout")
			return
		}
		c, err := d.Purchases.Checkout(r.Context(), playerID, id)
		if errors.Is(err, store.ErrPurchaseNotFound) {
			WriteError(w, r, http.StatusNotFound, "checkout_not_found", "no such checkout")
			return
		}
		if err != nil {
			d.refusePurchase(w, r, err)
			return
		}
		writeJSON(w, viewCheckout(c))
	}
}

// --- webhooks ---

// readWebhook reads a delivery's raw body, which the signature is over.
func readWebhook(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBytes))
	if err != nil {
		WriteError(w, r, http.StatusRequestEntityTooLarge, "body_too_large", "the delivery is larger than this service reads")
		return nil, false
	}
	return body, true
}

// webhookAnswer writes a webhook's answer. A delivery that does not verify is 400, so the sender
// sees it in its dashboard and a forger learns nothing beyond "no"; a failure the sender should
// retry is 5xx; everything else is 200 with the outcome.
func (d Deps) webhookAnswer(w http.ResponseWriter, r *http.Request, source, outcome string, err error) {
	switch {
	case err == nil:
		writeJSON(w, map[string]string{"outcome": outcome})
	case errors.Is(err, payments.ErrInvalidReceipt):
		if d.Logger != nil {
			d.Logger.WarnContext(r.Context(), "payment webhook refused", "source", source, "error", err.Error(), "request_id", RequestID(r.Context()))
		}
		WriteError(w, r, http.StatusBadRequest, "invalid_notification", "the delivery did not verify")
	case errors.Is(err, purchases.ErrStoreNotConfigured):
		WriteError(w, r, http.StatusNotFound, "store_not_configured", "this deployment takes no notifications from that store")
	case errors.Is(err, purchases.ErrDriverNotConfigured):
		WriteError(w, r, http.StatusNotFound, "payment_driver_not_configured", "this deployment has no such web payment driver")
	case errors.Is(err, payments.ErrStoreUnavailable):
		WriteError(w, r, http.StatusServiceUnavailable, "store_unavailable", "the store could not be asked; retry")
	default:
		if d.Logger != nil {
			d.Logger.ErrorContext(r.Context(), "payment webhook failed", "source", source, "error", err.Error(), "request_id", RequestID(r.Context()))
		}
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
	}
}

// WebhookApple answers POST /webhooks/economy/apple: an App Store Server Notification v2, verified
// by its own signature chain.
func WebhookApple(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, ok := readWebhook(w, r)
		if !ok {
			return
		}
		if d.Purchases == nil {
			d.webhookAnswer(w, r, payments.StoreApple, "", purchases.ErrStoreNotConfigured)
			return
		}
		outcome, err := d.Purchases.HandleApple(r.Context(), body)
		d.webhookAnswer(w, r, payments.StoreApple, outcome, err)
	}
}

// WebhookGoogle answers POST /webhooks/economy/google: a Pub/Sub push of a Real-time Developer
// Notification, authenticated by the push's OIDC token.
func WebhookGoogle(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, ok := readWebhook(w, r)
		if !ok {
			return
		}
		if d.Purchases == nil {
			d.webhookAnswer(w, r, payments.StoreGoogle, "", purchases.ErrStoreNotConfigured)
			return
		}
		outcome, err := d.Purchases.HandleGoogle(r.Context(), r.Header.Get("Authorization"), body)
		d.webhookAnswer(w, r, payments.StoreGoogle, outcome, err)
	}
}

// WebhookDriver answers POST /webhooks/economy/payments/{driver}: a web payment driver's delivery,
// verified by the driver's signature scheme.
func WebhookDriver(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("driver")
		body, ok := readWebhook(w, r)
		if !ok {
			return
		}
		if d.Purchases == nil {
			d.webhookAnswer(w, r, name, "", purchases.ErrDriverNotConfigured)
			return
		}
		outcome, err := d.Purchases.HandleDriver(r.Context(), name, r.Header, body)
		d.webhookAnswer(w, r, name, outcome, err)
	}
}

// --- staff ---

// AdminPurchases answers GET /api/admin/economy/players/{id}/purchases: a player's purchases with
// their history, and what refunds left the player owing.
func AdminPurchases(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, ok := pathUUID(w, r, "id")
		if !ok {
			return
		}
		out := struct {
			PlayerID  string                 `json:"player_id"`
			Purchases []staffPurchaseView    `json:"purchases"`
			Debts     []store.CurrencyAmount `json:"debts"`
		}{PlayerID: playerID.String(), Purchases: []staffPurchaseView{}, Debts: []store.CurrencyAmount{}}
		if d.Purchases != nil {
			list, events, debts, err := d.Purchases.PlayerPurchases(r.Context(), playerID, purchaseListLimit)
			if err != nil {
				d.refusePurchase(w, r, err)
				return
			}
			for _, p := range list {
				out.Purchases = append(out.Purchases, viewStaffPurchase(p, events[p.ID]))
			}
			out.Debts = debts
		}
		writeJSON(w, out)
	}
}

// AdminPurchaseRefund answers POST /api/admin/economy/purchases/{id}/refund: reverse a purchase's
// grant by hand, by its refund policy. It moves no money at the store or processor.
func AdminPurchaseRefund(d Deps) http.HandlerFunc { return adminPurchaseAction(d, "refund") }

// AdminPurchaseRegrant answers POST /api/admin/economy/purchases/{id}/regrant: grant a held,
// refunded or revoked purchase again by hand.
func AdminPurchaseRegrant(d Deps) http.HandlerFunc { return adminPurchaseAction(d, "regrant") }

func adminPurchaseAction(d Deps, action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		purchaseID, ok := pathUUID(w, r, "id")
		if !ok {
			return
		}
		var body struct {
			Reason string `json:"reason"`
		}
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid request: "+err.Error())
			return
		}
		reason := sanitiseReason(body.Reason)
		if reason == "" {
			WriteError(w, r, http.StatusBadRequest, "missing_reason", "a staff "+action+" needs a reason: it is the audit record of why")
			return
		}
		if d.Purchases == nil {
			WriteError(w, r, http.StatusNotFound, "purchase_not_found", "no such purchase")
			return
		}
		var (
			p       store.StorePurchase
			changed bool
			err     error
		)
		if action == "refund" {
			p, changed, err = d.Purchases.StaffRefund(r.Context(), purchaseID, id.Actor, reason)
		} else {
			p, changed, err = d.Purchases.StaffRegrant(r.Context(), purchaseID, id.Actor, reason)
		}
		if err != nil {
			d.refusePurchase(w, r, err)
			return
		}
		if d.Logger != nil {
			d.Logger.InfoContext(r.Context(), "staff purchase "+action,
				"actor", id.ActorName(), "purchase_id", purchaseID.String(), "player_id", p.PlayerID.String(),
				"reason", reason, "changed", changed, "request_id", RequestID(r.Context()))
		}
		events, err := d.Purchases.PurchaseEvents(r.Context(), p.ID)
		if err != nil {
			d.refusePurchase(w, r, err)
			return
		}
		writeJSON(w, struct {
			Changed  bool              `json:"changed"`
			Purchase staffPurchaseView `json:"purchase"`
		}{changed, viewStaffPurchase(p, events)})
	}
}

// sanitiseReason bounds a staff reason to 200 printable characters: it reaches a column and a log.
func sanitiseReason(raw string) string {
	out := make([]rune, 0, len(raw))
	for _, c := range raw {
		if c < 0x20 || c == 0x7f {
			continue
		}
		if len(out) >= 200 {
			break
		}
		out = append(out, c)
	}
	s := string(out)
	for len(s) > 0 && s[0] == ' ' {
		s = s[1:]
	}
	for len(s) > 0 && s[len(s)-1] == ' ' {
		s = s[:len(s)-1]
	}
	return s
}
