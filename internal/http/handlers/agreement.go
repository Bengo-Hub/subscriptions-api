package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Bengo-Hub/httpware"
	"github.com/Bengo-Hub/pagination"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/subscription-service/internal/modules/agreements"
	"github.com/bengobox/subscription-service/internal/modules/subscriptions"
)

// AgreementHandler serves the plan agreement: an admin of a company reads, downloads and accepts
// it, and the platform owner sees every company's agreement but never accepts one.
type AgreementHandler struct {
	log  *zap.Logger
	svc  *agreements.Service
	subs *subscriptions.Service
}

// NewAgreementHandler creates the handler.
func NewAgreementHandler(log *zap.Logger, svc *agreements.Service, subs *subscriptions.Service) *AgreementHandler {
	return &AgreementHandler{log: log.Named("agreements.handler"), svc: svc, subs: subs}
}

// signerRoles may read and accept an agreement for their own company: its admins and an owner.
var signerRoles = append([]string{"owner"}, tenantAdminRoles...)

// signerTenant is the company the signed-in person may sign for. It comes from the token alone: a
// platform owner who looks at a customer's dashboard, or a service, never signs for the customer.
func signerTenant(r *http.Request) (uuid.UUID, *authclient.Claims, bool) {
	claims, ok := authclient.ClaimsFromContext(r.Context())
	if !ok || claims == nil || claims.IsPlatformOwner || claims.IsService {
		return uuid.Nil, nil, false
	}
	own, err := claims.TenantUUID()
	if err != nil || own == nil || *own == uuid.Nil {
		return uuid.Nil, nil, false
	}
	for _, role := range signerRoles {
		if claims.HasRole(role) {
			return *own, claims, true
		}
	}
	return uuid.Nil, nil, false
}

// readerTenant is the company whose agreement the caller may read: their own as its admin, or the
// one a platform owner selected or named in the path.
func (h *AgreementHandler) readerTenant(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	if httpware.IsPlatformOwner(r.Context()) {
		id, ok := callerTenantID(r)
		if chi.URLParam(r, "tenant_id") != "" {
			id, ok = pathTenantID(r)
		}
		if !ok {
			h.refuse(w, http.StatusBadRequest, "Choose a business first.", "")
		}
		return id, ok
	}
	id, _, ok := signerTenant(r)
	if !ok {
		h.refuse(w, http.StatusForbidden, "Only an admin of the business can open its plan agreement.", "not_admin")
	}
	return id, ok
}

func checkoutOf(r *http.Request) agreements.Checkout {
	q := r.URL.Query()
	return agreements.Checkout{PlanCode: q.Get("plan_code"), BillingCycle: q.Get("billing_cycle")}
}

// agreementState is the state with what the caller may do about it.
type agreementState struct {
	agreements.State
	CanAccept bool `json:"can_accept"`
}

// State godoc
// @Summary Plan agreement state
// @Description Whether the business accepted the agreement of its present plan, price and terms.
// @Tags Agreements
// @Produce json
// @Security BearerAuth
// @Success 200 {object} map[string]interface{}
// @Router /subscription/agreement/state [get]
func (h *AgreementHandler) State(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := callerTenantID(r)
	if !ok {
		h.refuse(w, http.StatusBadRequest, "Choose a business first.", "")
		return
	}
	st, err := h.svc.State(r.Context(), tenantID)
	if err != nil {
		h.fail(w, tenantID, err)
		return
	}
	own, _, signer := signerTenant(r)
	signer = signer && own == tenantID
	if !signer && !httpware.IsPlatformOwner(r.Context()) {
		// The person who signed is shown to admins only.
		st.Last, st.AcceptedID = nil, nil
	}
	writeJSON(w, http.StatusOK, agreementState{State: st, CanAccept: signer})
}

// Get godoc
// @Summary Plan agreement
// @Description The agreement to read: the accepted one, else the one to accept. With plan_code (and
// @Description billing_cycle) it is the agreement of a plan about to be bought.
// @Tags Agreements
// @Produce json
// @Security BearerAuth
// @Param plan_code query string false "Plan to buy"
// @Param billing_cycle query string false "MONTHLY, QUARTERLY, SEMI_ANNUAL or ANNUAL"
// @Success 200 {object} map[string]interface{}
// @Failure 403 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Router /subscription/agreement [get]
func (h *AgreementHandler) Get(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.readerTenant(w, r)
	if !ok {
		return
	}
	v, err := h.svc.View(r.Context(), tenantID, checkoutOf(r))
	if err != nil {
		h.fail(w, tenantID, err)
		return
	}
	own, _, signer := signerTenant(r)
	writeJSON(w, http.StatusOK, struct {
		*agreements.View
		CanAccept bool `json:"can_accept"`
	}{v, signer && own == tenantID})
}

// PDF serves the same agreement as Get as a PDF.
func (h *AgreementHandler) PDF(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.readerTenant(w, r)
	if !ok {
		return
	}
	b, name, err := h.svc.ViewPDF(r.Context(), tenantID, checkoutOf(r))
	if err != nil {
		h.fail(w, tenantID, err)
		return
	}
	writePDF(w, name, b)
}

func writePDF(w http.ResponseWriter, name string, b []byte) {
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", `inline; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "private, no-store")
	_, _ = w.Write(b)
}

type acceptAgreementRequest struct {
	PlanCode     string `json:"plan_code"`
	BillingCycle string `json:"billing_cycle"`
	SHA256       string `json:"document_sha256"`
	Name         string `json:"full_name"`
	Title        string `json:"job_title"`
	Authorised   bool   `json:"authorised"`
}

// Accept godoc
// @Summary Accept the plan agreement
// @Description An admin of the business accepts the agreement they read. The exact text, its
// @Description SHA-256, who accepted, when and from where are kept for good. The platform owner
// @Description cannot accept for a customer.
// @Tags Agreements
// @Accept json
// @Produce json
// @Security BearerAuth
// @Success 201 {object} map[string]interface{}
// @Failure 400 {object} map[string]string
// @Failure 403 {object} map[string]string
// @Failure 409 {object} map[string]string
// @Router /subscription/agreement/accept [post]
func (h *AgreementHandler) Accept(w http.ResponseWriter, r *http.Request) {
	tenantID, claims, ok := signerTenant(r)
	if !ok {
		h.refuse(w, http.StatusForbidden, "Only an admin of the business can accept its plan agreement.", "not_admin")
		return
	}
	var in acceptAgreementRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		h.refuse(w, http.StatusBadRequest, "The request could not be read.", "")
		return
	}
	userID, _ := claims.UserID()
	row, err := h.svc.Accept(r.Context(), tenantID, agreements.AcceptInput{
		Checkout: agreements.Checkout{PlanCode: in.PlanCode, BillingCycle: in.BillingCycle},
		SHA256:   in.SHA256, Name: in.Name, Title: in.Title, Authorised: in.Authorised,
		UserID: userID, Email: claims.Email, IP: requestIP(r), UserAgent: r.UserAgent(),
	})
	if err != nil {
		h.fail(w, tenantID, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id": row.ID, "accepted_at": row.AcceptedAt, "terms_version": row.TermsVersion, "document_sha256": row.DocumentSha256,
	})
}

// List returns the accepted agreements of a company, newest first.
func (h *AgreementHandler) List(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.readerTenant(w, r)
	if !ok {
		return
	}
	p := pagination.Parse(r)
	rows, total, err := h.svc.Accepted(r.Context(), tenantID, p.Limit, p.Offset)
	if err != nil {
		h.fail(w, tenantID, err)
		return
	}
	writeJSON(w, http.StatusOK, pagination.NewResponse(rows, total, p))
}

// AcceptedPDF serves the PDF of one accepted agreement of the caller's company.
func (h *AgreementHandler) AcceptedPDF(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.readerTenant(w, r)
	if !ok {
		return
	}
	h.acceptedPDF(w, r, tenantID)
}

// AdminAcceptedPDF serves the PDF of any accepted agreement (platform owner only).
func (h *AgreementHandler) AdminAcceptedPDF(w http.ResponseWriter, r *http.Request) {
	h.acceptedPDF(w, r, uuid.Nil)
}

func (h *AgreementHandler) acceptedPDF(w http.ResponseWriter, r *http.Request, tenantID uuid.UUID) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		h.fail(w, tenantID, agreements.ErrNotFound)
		return
	}
	a, err := h.svc.AcceptedPDF(r.Context(), tenantID, id)
	if err != nil {
		h.fail(w, tenantID, err)
		return
	}
	writePDF(w, agreements.FileName(a.PlanCode, a.AcceptedAt), a.Pdf)
}

// AdminList returns every company that needs an agreement with its state (platform owner only).
// Query: status (waiting or accepted), search, page, limit.
func (h *AgreementHandler) AdminList(w http.ResponseWriter, r *http.Request) {
	p, q := pagination.Parse(r), r.URL.Query()
	rows, total, err := h.svc.Companies(r.Context(), agreements.Filter{
		Status: q.Get("status"), Search: q.Get("search"), Limit: p.Limit, Offset: p.Offset,
	})
	if err != nil {
		h.fail(w, uuid.Nil, err)
		return
	}
	writeJSON(w, http.StatusOK, pagination.NewResponse(rows, total, p))
}

// AdminSend emails both copies of an accepted agreement again (platform owner only).
func (h *AgreementHandler) AdminSend(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		h.fail(w, uuid.Nil, agreements.ErrNotFound)
		return
	}
	if err := h.svc.SendAgain(r.Context(), id); err != nil {
		if errors.Is(err, agreements.ErrNotFound) {
			h.fail(w, uuid.Nil, err)
			return
		}
		h.log.Warn("agreement copy not sent again", zap.String("agreement_id", id.String()), zap.Error(err))
		h.refuse(w, http.StatusBadGateway, "The email could not be sent. Try again later.", "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sent": true, "at": time.Now().UTC()})
}

// AdminGetTerms returns the general terms in force with the default text (platform owner only).
func (h *AgreementHandler) AdminGetTerms(w http.ResponseWriter, r *http.Request) {
	t, err := h.subs.TermsSettings(r.Context())
	h.answer(w, t, err)
}

// AdminPutTerms publishes a new version of the general terms (platform owner only). Every company is
// then asked to accept again.
func (h *AgreementHandler) AdminPutTerms(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10)).Decode(&in); err != nil {
		h.refuse(w, http.StatusBadRequest, "The request could not be read.", "")
		return
	}
	t, err := h.subs.PublishTerms(r.Context(), in.Content, time.Now())
	h.answer(w, t, err)
}

// AdminDeleteTerms goes back to the default general terms (platform owner only).
func (h *AgreementHandler) AdminDeleteTerms(w http.ResponseWriter, r *http.Request) {
	t, err := h.subs.ResetTerms(r.Context())
	h.answer(w, t, err)
}

// AdminGetProvider returns the company details printed on agreements (platform owner only).
func (h *AgreementHandler) AdminGetProvider(w http.ResponseWriter, r *http.Request) {
	p, err := h.svc.Provider(r.Context())
	h.answer(w, p, err)
}

// AdminPutProvider changes them; an empty field uses the default (platform owner only).
func (h *AgreementHandler) AdminPutProvider(w http.ResponseWriter, r *http.Request) {
	var in agreements.Provider
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		h.refuse(w, http.StatusBadRequest, "The request could not be read.", "")
		return
	}
	p, err := h.svc.SetProvider(r.Context(), in)
	h.answer(w, p, err)
}

func (h *AgreementHandler) answer(w http.ResponseWriter, v any, err error) {
	if err != nil {
		h.fail(w, uuid.Nil, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (h *AgreementHandler) refuse(w http.ResponseWriter, code int, message, reason string) {
	body := map[string]string{"error": message}
	if reason != "" {
		body["reason"] = reason
	}
	writeJSON(w, code, body)
}

// fail answers a service error in words the person can use.
func (h *AgreementHandler) fail(w http.ResponseWriter, tenantID uuid.UUID, err error) {
	for _, invalid := range []error{agreements.ErrInvalid, subscriptions.ErrInvalidTerms} {
		if errors.Is(err, invalid) {
			h.refuse(w, http.StatusBadRequest, sentence(strings.TrimPrefix(err.Error(), invalid.Error()+": ")), "invalid")
			return
		}
	}
	for _, known := range []struct {
		err    error
		code   int
		reason string
	}{
		{agreements.ErrNoPlan, http.StatusNotFound, "no_plan"},
		{agreements.ErrNotNeeded, http.StatusNotFound, "not_needed"},
		{agreements.ErrNotFound, http.StatusNotFound, "not_found"},
		{subscriptions.ErrPlanNotFound, http.StatusNotFound, "plan_not_found"},
		{agreements.ErrChanged, http.StatusConflict, "changed"},
	} {
		if errors.Is(err, known.err) {
			h.refuse(w, known.code, sentence(known.err.Error()), known.reason)
			return
		}
	}
	h.log.Error("plan agreement request failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
	h.refuse(w, http.StatusInternalServerError, "The plan agreement could not be handled now. Try again in a moment.", "")
}

// sentence turns an error text into a sentence for the screen.
func sentence(s string) string {
	first, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return strings.TrimSuffix(string(unicode.ToUpper(first))+s[n:], ".") + "."
}
