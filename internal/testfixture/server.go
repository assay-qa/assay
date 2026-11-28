// Package testfixture provides a self-contained local HTTP checkout fixture for Assay E2E tests.
package testfixture

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
)

// Options configures failure and drift injection modes on the fixture server.
type Options struct {
	DriftMode  bool
	Bug500Mode bool
}

// Server wraps an httptest.Server with helper accessors for integration assertions.
type Server struct {
	*httptest.Server
	opts          Options
	analyticsHits atomic.Int64
}

// NewServer starts a local HTTP fixture server on 127.0.0.1 with an ephemeral port.
func NewServer(opts Options) *Server {
	s := &Server{opts: opts}
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/analytics/track", s.handleAnalytics)
	mux.HandleFunc("/cart", s.handleCart)
	mux.HandleFunc("/api/v2/promo/preview", s.handlePromoPreview)
	mux.HandleFunc("/checkout", s.handleCheckout)
	mux.HandleFunc("/api/v2/orders", s.handleOrders)
	mux.HandleFunc("/order/confirmed", s.handleConfirmed)
	s.Server = httptest.NewServer(mux)
	return s
}

// AnalyticsHits returns the number of unblocked requests received on /analytics/track.
func (s *Server) AnalyticsHits() int64 {
	return s.analyticsHits.Load()
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"ok":             true,
		"analytics_hits": s.analyticsHits.Load(),
	})
}

func (s *Server) handleAnalytics(w http.ResponseWriter, _ *http.Request) {
	s.analyticsHits.Add(1)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCart(w http.ResponseWriter, _ *http.Request) {
	applyLabel := "Apply"
	applyID := "promo-apply-btn"
	applyTestID := "apply-promo-btn"
	if s.opts.DriftMode {
		applyLabel = "Apply Discount Code"
		applyID = "discount-confirm-btn"
		applyTestID = "discount-confirm-btn"
	}

	html := fmt.Sprintf(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <title>Acme Shop - Cart</title>
  <style>
    body { font-family: system-ui, sans-serif; padding: 40px; background: #f8fafc; color: #0f172a; }
    .card { max-width: 520px; margin: auto; background: #fff; padding: 24px; border-radius: 10px; }
    .badge { background: #dcfce7; color: #166534; padding: 4px 8px; border-radius: 999px; font-size: 12px; font-weight: 700; }
  </style>
</head>
<body>
  <div class="card">
    <h1>Your Shopping Cart</h1>
    <div class="row"><span>Blue Mug</span> <span>$24.00</span></div>
    <div>
      <label for="promo-input">Promo code</label><br/>
      <input id="promo-input" data-testid="promo-code-input" placeholder="Enter code" />
      <button id="%s" data-testid="%s" type="button">%s</button>
      <div id="promo-error" role="alert"></div>
    </div>
    <div>
      <strong>Total</strong>
      <span data-testid="discount-badge" class="badge" hidden>20%% OFF</span>
      <span id="cart-total" data-testid="cart-total">$24.00</span>
    </div>
    <a href="/checkout" data-testid="checkout-link">Proceed to Checkout</a>
  </div>
  <script>
    fetch("/analytics/track?event=cart_view").catch(() => {});
    sessionStorage.removeItem("promo_code");
    sessionStorage.setItem("cart_total", "$24.00");
    document.getElementById("%s").addEventListener("click", async () => {
      const code = document.getElementById("promo-input").value.trim();
      const err = document.getElementById("promo-error");
      err.textContent = "";
      const res = await fetch("/api/v2/promo/preview", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ code })
      });
      if (!res.ok) {
        err.textContent = "Promo service error (" + res.status + ")";
        console.error("Promo API failed with status " + res.status);
        return;
      }
      const data = await res.json();
      if (data.valid) {
        document.getElementById("cart-total").textContent = data.newTotal;
        document.querySelector('[data-testid="discount-badge"]').hidden = false;
        sessionStorage.setItem("promo_code", data.code);
        sessionStorage.setItem("cart_total", data.newTotal);
      } else {
        err.textContent = "Invalid promo code";
      }
    });
  </script>
</body>
</html>`, applyID, applyTestID, applyLabel, applyID)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(html))
}

func (s *Server) handlePromoPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	if s.opts.Bug500Mode {
		writeJSONResponse(w, http.StatusInternalServerError, map[string]any{
			"error": "TypeError: promoRules.calculate is not a function",
		})
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if strings.TrimSpace(req.Code) == "SAVE20" {
		writeJSONResponse(w, http.StatusOK, map[string]any{
			"code":        "SAVE20",
			"discountPct": 20,
			"newTotal":    "$19.20",
			"valid":       true,
		})
		return
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"code":        req.Code,
		"discountPct": 0,
		"newTotal":    "$24.00",
		"valid":       false,
	})
}

func (s *Server) handleCheckout(w http.ResponseWriter, _ *http.Request) {
	html := `<!doctype html>
<html lang="en">
<head><meta charset="utf-8" /><title>Acme Shop - Checkout</title></head>
<body>
  <div class="card">
    <h1>Checkout</h1>
    <p>Summary Total: <strong id="summary-total" data-testid="checkout-total">$24.00</strong></p>
    <button id="place-order-btn" data-testid="place-order-btn" type="button">Place Order</button>
  </div>
  <script>
    const total = sessionStorage.getItem("cart_total") || "$24.00";
    document.getElementById("summary-total").textContent = total;
    document.getElementById("place-order-btn").addEventListener("click", async () => {
      const promo = sessionStorage.getItem("promo_code") || "";
      const res = await fetch("/api/v2/orders", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ promo, total })
      });
      if (res.ok) {
        const data = await res.json();
        window.location.href = "/order/confirmed?id=" + encodeURIComponent(data.orderId) + "&total=" + encodeURIComponent(data.total);
      }
    });
  </script>
</body>
</html>`
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(html))
}

func (s *Server) handleOrders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONResponse(w, http.StatusMethodNotAllowed, map[string]any{"error": "method_not_allowed"})
		return
	}
	var req struct {
		Total string `json:"total"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	total := req.Total
	if total == "" {
		total = "$24.00"
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"orderId": "ORD-1001",
		"status":  "confirmed",
		"total":   total,
	})
}

func (s *Server) handleConfirmed(w http.ResponseWriter, r *http.Request) {
	orderID := r.URL.Query().Get("id")
	if orderID == "" {
		orderID = "ORD-1001"
	}
	total := r.URL.Query().Get("total")
	if total == "" {
		total = "$24.00"
	}
	html := fmt.Sprintf(`<!doctype html>
<html lang="en">
<head><meta charset="utf-8" /><title>Order Confirmed</title></head>
<body>
  <h1>Order Confirmed</h1>
  <p>Order ID: <strong data-testid="order-id">%s</strong></p>
  <p>Paid Total: <strong data-testid="order-total">%s</strong></p>
</body>
</html>`, orderID, total)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(html))
}

func writeJSONResponse(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
