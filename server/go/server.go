package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/stripe/stripe-go/v72"
	"github.com/stripe/stripe-go/v72/paymentintent"
	"github.com/stripe/stripe-go/v72/webhook"
)

// getProductsMap centralise la liste des produits (prix en centimes)
func getProductsMap() map[string]struct {
	Name  string
	Price int64 // cents
} {
	return map[string]struct {
		Name  string
		Price int64
	}{
		"basic":      {Name: "Produit Basic", Price: 1499},
		"pro":        {Name: "Produit Pro", Price: 4900},
		"enterprise": {Name: "Produit Enterprise", Price: 12900},
		"chaussure":  {Name: "Chaussure", Price: 7999},
		"telephone":  {Name: "Téléphone", Price: 14999},
		"ordinateur": {Name: "Ordinateur", Price: 59999},
	}
}

// handleProducts expose la liste des produits
func handleProducts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	prods := getProductsMap()
	type Product struct {
		ID         string `json:"id"`
		Name       string `json:"name"`
		PriceCents int64  `json:"priceCents"`
	}
	out := make([]Product, 0, len(prods))
	for id, p := range prods {
		out = append(out, Product{ID: id, Name: p.Name, PriceCents: p.Price})
	}
	writeJSON(w, out)
}

func main() {
	err := godotenv.Load()
	if err != nil {
		log.Fatal("Error loading .env file")
	}

	stripe.Key = os.Getenv("STRIPE_SECRET_KEY")

	// For sample support and debugging, not required for production:
	stripe.SetAppInfo(&stripe.AppInfo{
		Name:    "stripe-samples/accept-a-payment/payment-element",
		Version: "0.0.1",
		URL:     "https://github.com/stripe-samples",
	})

	// Middleware CORS
	corsMiddleware := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")

			if r.Method == "OPTIONS" {
				w.WriteHeader(http.StatusOK)
				return
			}

			h.ServeHTTP(w, r)
		})
	}

	http.Handle("/", http.FileServer(http.Dir(os.Getenv("STATIC_DIR"))))
	http.HandleFunc("/config", handleConfig)
	http.HandleFunc("/create-payment-intent", handleCreatePaymentIntent)
	http.HandleFunc("/products", handleProducts)
	http.HandleFunc("/webhook", handleWebhook)
	http.HandleFunc("/mobile/cinetpay/initiate", handleCinetPayInitiate)
	http.HandleFunc("/mobile/cinetpay/notify", handleCinetPayNotify)

	log.Println("server running at 0.0.0.0:4242")
	http.ListenAndServe("0.0.0.0:4242", corsMiddleware(http.DefaultServeMux))
}

// ErrorResponseMessage represents the structure of the error
// object sent in failed responses.
type ErrorResponseMessage struct {
	Message string `json:"message"`
}

// ErrorResponse represents the structure of the error object sent
// in failed responses.
type ErrorResponse struct {
	Error *ErrorResponseMessage `json:"error"`
}

func handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, struct {
		PublishableKey string `json:"publishableKey"`
	}{
		PublishableKey: os.Getenv("STRIPE_PUBLISHABLE_KEY"),
	})
}

func handleCreatePaymentIntent(w http.ResponseWriter, r *http.Request) {
	// Accept either a raw amount or a product/qty to compute amount server-side
	var req struct {
		Amount    int64             `json:"amount"`
		Currency  string            `json:"currency"`
		ProductID string            `json:"productId,omitempty"`
		Quantity  int64             `json:"quantity,omitempty"`
		Metadata  map[string]string `json:"metadata,omitempty"`
	}

	// Parse request body
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONErrorMessage(w, "Failed to read request body", http.StatusBadRequest)
		return
	}

	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONErrorMessage(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	// Normalize currency to uppercase for validation/Stripe API
	req.Currency = strings.ToUpper(req.Currency)

    // Catalogue centralisé (prix en centimes)
    products := getProductsMap()

	// Compute amount server-side if product is provided
	if req.ProductID != "" {
		prod, ok := products[req.ProductID]
		if !ok {
			writeJSONErrorMessage(w, "Produit inconnu", http.StatusBadRequest)
			return
		}
		qty := req.Quantity
		if qty <= 0 {
			qty = 1
		}
		req.Amount = prod.Price * qty
		if req.Metadata == nil {
			req.Metadata = map[string]string{}
		}
		req.Metadata["product_id"] = req.ProductID
		req.Metadata["product_name"] = prod.Name
		req.Metadata["quantity"] = fmt.Sprintf("%d", qty)
	}

	// Validation du montant (après éventuel calcul produit)
	if req.Amount <= 0 {
		writeJSONErrorMessage(w, "Le montant doit être supérieur à 0", http.StatusBadRequest)
		return
	}

	// Validation de la devise
	validCurrencies := []string{"EUR", "USD", "GBP"}
	valid := false
	for _, c := range validCurrencies {
		if c == req.Currency {
			valid = true
			break
		}
	}
	if !valid {
		writeJSONErrorMessage(w, fmt.Sprintf("Devise invalide. Les devises acceptées sont: %v", validCurrencies), http.StatusBadRequest)
		return
	}

	// Création du PaymentIntent avec métadonnées
	params := &stripe.PaymentIntentParams{
		Amount:   stripe.Int64(req.Amount),
		Currency: stripe.String(req.Currency),
		AutomaticPaymentMethods: &stripe.PaymentIntentAutomaticPaymentMethodsParams{
			Enabled: stripe.Bool(true),
		},
	}
	for key, value := range req.Metadata {
		params.AddMetadata(key, value)
	}

	// Ajout de logs pour le débogage
	log.Printf("Création du PaymentIntent avec les paramètres: amount=%d, currency=%s", req.Amount, req.Currency)

	// Création du PaymentIntent
	pi, err := paymentintent.New(params)
	if err != nil {
		// Gestion des erreurs Stripe
		if stripeErr, ok := err.(*stripe.Error); ok {
			log.Printf("Erreur Stripe: %v", stripeErr)
			writeJSONErrorMessage(w, fmt.Sprintf("Erreur Stripe: %s", stripeErr.Msg), stripeErr.HTTPStatusCode)
			fmt.Printf("Other Stripe error occurred: %v\n", stripeErr.Error())
			writeJSONErrorMessage(w, stripeErr.Error(), 400)
		} else {
			fmt.Printf("Other error occurred: %v\n", err.Error())
			writeJSONErrorMessage(w, "Unknown server error", 500)
		}

		return
	}

	writeJSON(w, struct {
		ClientSecret string `json:"clientSecret"`
	}{
		ClientSecret: pi.ClientSecret,
	})
}

func handleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		log.Printf("io.ReadAll: %v", err)
		return
	}

	event, err := webhook.ConstructEvent(b, r.Header.Get("Stripe-Signature"), os.Getenv("STRIPE_WEBHOOK_SECRET"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		log.Printf("webhook.ConstructEvent: %v", err)
		return
	}

	if event.Type == "checkout.session.completed" {
		fmt.Println("Checkout Session completed!")
	}

	writeJSON(w, nil)
}

func handleCinetPayInitiate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Amount      float64 `json:"amount"` // in major units (e.g., EUR or XOF)
		Currency    string  `json:"currency"`
		Phone       string  `json:"phone"`
		Description string  `json:"description"`
		OrderID     string  `json:"orderId"`
		ProductID   string  `json:"productId,omitempty"`
		Quantity    int64   `json:"quantity,omitempty"`
		// Champs client optionnels pour carte
		CustomerID      string `json:"customerId,omitempty"`
		CustomerName    string `json:"customerName,omitempty"`
		CustomerSurname string `json:"customerSurname,omitempty"`
		CustomerEmail   string `json:"customerEmail,omitempty"`
		CustomerAddress string `json:"customerAddress,omitempty"`
		CustomerCity    string `json:"customerCity,omitempty"`
		CustomerCountry string `json:"customerCountry,omitempty"`
		CustomerState   string `json:"customerState,omitempty"`
		CustomerZipCode string `json:"customerZipCode,omitempty"`
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONErrorMessage(w, "Failed to read request body", http.StatusBadRequest)
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONErrorMessage(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	// Normaliser devise (uppercase) et lire devise autorisée depuis env
	req.Currency = strings.ToUpper(strings.TrimSpace(req.Currency))
	allowedCurrency := strings.ToUpper(strings.TrimSpace(os.Getenv("CINETPAY_ALLOWED_CURRENCY")))
	if allowedCurrency == "" {
		// Par défaut, CinetPay encaisse en devise locale (ex: XOF). Ajustez selon votre compte.
		allowedCurrency = "XOF"
	}

	// Log d'entrée pour diagnostic
	log.Printf("[CinetPay:init] currency=%s amount=%.2f phone=%s productId=%s qty=%d", req.Currency, req.Amount, req.Phone, req.ProductID, req.Quantity)

    // Catalogue centralisé (prix en centimes)
    products := getProductsMap()

	// Si productId est fourni, calculer le montant côté serveur et ignorer Amount du client
	if strings.TrimSpace(req.ProductID) != "" {
		prod, ok := products[req.ProductID]
		if !ok {
			writeJSONErrorMessage(w, "Produit inconnu", http.StatusBadRequest)
			return
		}
		qty := req.Quantity
		if qty <= 0 {
			qty = 1
		}
		totalCents := prod.Price * qty
		// Notre catalogue est en centimes EUR. Convertir si la devise CinetPay est locale (ex: XOF)
		eurMajor := float64(totalCents) / 100.0
		if req.Currency == "USD" {
			// USD: pas de contrainte multiple de 5, autorise décimales
			req.Amount = eurMajor
		} else {
			// Conversion EUR -> devise locale via taux configurable
			rateStr := strings.TrimSpace(os.Getenv("CINETPAY_EUR_TO_XOF_RATE"))
			rate := 655.0
			if rateStr != "" {
				if v, err := strconv.ParseFloat(rateStr, 64); err == nil && v > 0 {
					rate = v
				}
			}
			localAmount := eurMajor * rate // unités majeures locales (ex: XOF)
			// Arrondir par excès à l'entier
			ceilInt := math.Ceil(localAmount)
			// Puis au multiple de 5 supérieur (contrainte CinetPay hors USD)
			ceil5 := math.Ceil(ceilInt/5.0) * 5.0
			req.Amount = ceil5
		}
		if req.Description == "" {
			req.Description = fmt.Sprintf("%s x%d", prod.Name, qty)
		}
	}

	if req.Amount <= 0 {
		writeJSONErrorMessage(w, "Le montant doit être supérieur à 0", http.StatusBadRequest)
		return
	}
	if req.Phone == "" {
		writeJSONErrorMessage(w, "Le numéro de téléphone est requis", http.StatusBadRequest)
		return
	}

	// Valider la devise par rapport au compte
	if req.Currency == "" {
		req.Currency = allowedCurrency
	}
	if req.Currency != allowedCurrency {
		writeJSONErrorMessage(w, fmt.Sprintf("Devise non autorisée pour votre compte. Attendu: %s", allowedCurrency), http.StatusBadRequest)
		return
	}

	// Normalisation automatique: pour devise ≠ USD, arrondir par excès à l’entier puis au multiple de 5
	if req.Currency != "USD" {
		ceilInt := math.Ceil(req.Amount)
		ceil5 := math.Ceil(ceilInt/5.0) * 5.0
		req.Amount = ceil5
	}

	siteID := os.Getenv("CINETPAY_SITE_ID")
	apiKey := os.Getenv("CINETPAY_API_KEY")
	returnURL := os.Getenv("CINETPAY_RETURN_URL")
	notifyURL := os.Getenv("CINETPAY_NOTIFY_URL")
	cancelURL := os.Getenv("CINETPAY_CANCEL_URL")

	// Vérifier URLs (CinetPay déconseille localhost)
	if strings.Contains(strings.ToLower(returnURL), "localhost") || strings.Contains(strings.ToLower(notifyURL), "localhost") {
		log.Println("Avertissement: return_url/notify_url ne doivent pas utiliser localhost. Utilisez 127.0.0.1 ou un tunnel (ngrok).")
	}

	// Appel réel CinetPay (voir doc officielle)
	baseURL := os.Getenv("CINETPAY_BASE_URL")
	if baseURL == "" {
		baseURL = "https://api-checkout.cinetpay.com"
	}
	endpoint := strings.TrimRight(baseURL, "/") + "/v2/payment"

	// Garantir un transaction_id
	txID := strings.TrimSpace(req.OrderID)
	if txID == "" {
		txID = fmt.Sprintf("ORD-%d", time.Now().UnixNano())
	}

	// metadata au format string
	meta := fmt.Sprintf("orderId=%s;productId=%s", txID, strings.TrimSpace(req.ProductID))

	payload := map[string]interface{}{
		"site_id":               siteID,
		"apikey":                apiKey,
		"transaction_id":        txID,
		"amount":                req.Amount,
		"currency":              req.Currency,
		"description":           req.Description,
		"return_url":            returnURL,
		"notify_url":            notifyURL,
		"cancel_url":            cancelURL,
		"channels":              "MOBILE_MONEY",
		"lang":                  "fr",
		"metadata":              meta,
		"customer_phone_number": req.Phone,
		// Optionnel: verrouiller le numéro pour faciliter le paiement mobile money
		"lock_phone_number": strings.ToLower(os.Getenv("CINETPAY_LOCK_PHONE")) == "true",
	}

	// Ajouter les champs client si fournis (utile pour carte)
	if req.CustomerID != "" {
		payload["customer_id"] = req.CustomerID
	}
	if req.CustomerName != "" {
		payload["customer_name"] = req.CustomerName
	}
	if req.CustomerSurname != "" {
		payload["customer_surname"] = req.CustomerSurname
	}
	if req.CustomerEmail != "" {
		payload["customer_email"] = req.CustomerEmail
	}
	if req.CustomerAddress != "" {
		payload["customer_address"] = req.CustomerAddress
	}
	if req.CustomerCity != "" {
		payload["customer_city"] = req.CustomerCity
	}
	if req.CustomerCountry != "" {
		payload["customer_country"] = req.CustomerCountry
	}
	if req.CustomerState != "" {
		payload["customer_state"] = req.CustomerState
	}
	if req.CustomerZipCode != "" {
		payload["customer_zip_code"] = req.CustomerZipCode
	}

	b, _ := json.Marshal(payload)
	hreq, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		writeJSONErrorMessage(w, "Erreur lors de la préparation de la requête CinetPay", http.StatusInternalServerError)
		return
	}
	hreq.Header.Set("Content-Type", "application/json")
	// Eviter l'erreur 1010 (User-Agent manquant)
	hreq.Header.Set("User-Agent", "elearning1000/1.0 (+https://example.com)")

	resp, err := http.DefaultClient.Do(hreq)
	if err != nil {
		log.Printf("CinetPay HTTP error: %v", err)
		writeJSONErrorMessage(w, "Echec de l'appel à CinetPay", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Essayer d'extraire code/message depuis le JSON CinetPay
		var perr map[string]interface{}
		_ = json.Unmarshal(respBody, &perr)
		msg := fmt.Sprintf("CinetPay a renvoyé %d", resp.StatusCode)
		if m, ok := perr["message"].(string); ok && m != "" {
			msg = fmt.Sprintf("%s: %s", msg, m)
		}
		if c, ok := perr["code"].(string); ok && c != "" {
			msg = fmt.Sprintf("%s (code=%s)", msg, c)
		}
		log.Printf("CinetPay non-2xx (%d): %s", resp.StatusCode, string(respBody))
		writeJSONErrorMessage(w, msg, http.StatusBadGateway)
		return
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		log.Printf("CinetPay parse error: %v body=%s", err, string(respBody))
		writeJSONErrorMessage(w, "Réponse CinetPay illisible", http.StatusBadGateway)
		return
	}
	redirect := ""
	if v, ok := parsed["payment_url"].(string); ok && v != "" {
		redirect = v
	}
	if redirect == "" {
		if data, ok := parsed["data"].(map[string]interface{}); ok {
			if v, ok := data["payment_url"].(string); ok && v != "" {
				redirect = v
			}
		}
	}
	if redirect == "" {
		log.Printf("CinetPay response missing payment_url: %s", string(respBody))
		writeJSONErrorMessage(w, "payment_url manquant dans la réponse CinetPay", http.StatusBadGateway)
		return
	}

	writeJSON(w, struct {
		RedirectURL string `json:"redirectUrl"`
	}{RedirectURL: redirect})
}

func handleCinetPayNotify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	// Read and log the payload for now
	payload, _ := io.ReadAll(r.Body)
	log.Printf("CinetPay notify payload: %s", string(payload))
	// Respond 200 OK so CinetPay considers the notification delivered
	writeJSON(w, struct {
		Status string `json:"status"`
	}{Status: "ok"})
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		log.Printf("json.NewEncoder.Encode: %v", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := io.Copy(w, &buf); err != nil {
		log.Printf("io.Copy: %v", err)
		return
	}
}

func writeJSONError(w http.ResponseWriter, v interface{}, code int) {
	w.WriteHeader(code)
	writeJSON(w, v)
	return
}

func writeJSONErrorMessage(w http.ResponseWriter, message string, code int) {
	resp := &ErrorResponse{
		Error: &ErrorResponseMessage{
			Message: message,
		},
	}
	writeJSONError(w, resp, code)
}
