package enablebanking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kelseyhightower/envconfig"
	"github.com/martinohansen/ynabber"
	internallog "github.com/martinohansen/ynabber/internal/log"
)

// ErrRateLimit is returned when the API responds with HTTP 429 Too Many Requests.
var ErrRateLimit = errors.New("rate limited")

// ErrUnauthorized is returned when the API reports EXPIRED_SESSION. Enable
// Banking uses HTTP 401 for other errors too, so the response code alone must
// not trigger reauthorization.
var ErrUnauthorized = errors.New("session rejected by API")

const expiredSessionErrorCode = "EXPIRED_SESSION"

type apiErrorResponse struct {
	Error string `json:"error"`
}

const (
	// maxResponseBodyBytes caps how much of an EnableBanking response body we
	// buffer. 10 MB is far above any realistic API payload.
	maxResponseBodyBytes = 10 * 1024 * 1024

	publicIPAddressURL        = "https://api64.ipify.org"
	publicIPAddressTimeout    = 5 * time.Second
	maxIPAddressResponseBytes = 64
)

// psuHeaderASPSPs contains Enable Banking ASPSP names for banks known to need
// PSU headers for reliable transaction requests. The names must match the
// values returned by Enable Banking's GET /aspsps endpoint.
var psuHeaderASPSPs = map[string]struct{}{
	"bulder":           {},
	"sparebanken vest": {},
}

// Client handles HTTP communication with the EnableBanking API
type Client struct {
	BaseURL    string
	HTTPClient *http.Client
	logger     *slog.Logger
	config     Config
}

// NewClient creates a new EnableBanking API client
func NewClient(cfg Config, logger *slog.Logger) *Client {
	return &Client{
		BaseURL: enableBankingAPIBase,
		HTTPClient: &http.Client{
			Timeout: 10 * time.Second,
		},
		logger: logger,
		config: cfg,
	}
}

// TransactionsResponse represents the transactions response from the API
type TransactionsResponse struct {
	Transactions []EBTransaction `json:"transactions"`
	Pending      []EBTransaction `json:"pending"`
}

// EBTransaction represents a transaction from the EnableBanking API
type EBTransaction struct {
	EntryReference       interface{} `json:"entry_reference"`
	MerchantCategoryCode interface{} `json:"merchant_category_code"`
	TransactionAmount    struct {
		Currency string `json:"currency"`
		Amount   string `json:"amount"`
	} `json:"transaction_amount"`
	Creditor                    interface{} `json:"creditor"`
	CreditorAccount             interface{} `json:"creditor_account"`
	CreditorAgent               interface{} `json:"creditor_agent"`
	Debtor                      interface{} `json:"debtor"`
	DebtorAccount               interface{} `json:"debtor_account"`
	DebtorAgent                 interface{} `json:"debtor_agent"`
	BankTransactionCode         interface{} `json:"bank_transaction_code"`
	CreditDebitIndicator        string      `json:"credit_debit_indicator"`
	Status                      string      `json:"status"`
	BookingDate                 string      `json:"booking_date"`
	ValueDate                   string      `json:"value_date"`
	TransactionDate             interface{} `json:"transaction_date"`
	BalanceAfterTransaction     interface{} `json:"balance_after_transaction"`
	ReferenceNumber             interface{} `json:"reference_number"`
	ReferenceNumberSchema       interface{} `json:"reference_number_schema"`
	RemittanceInformation       []string    `json:"remittance_information"`
	DebtorAccountAdditionalID   interface{} `json:"debtor_account_additional_identification"`
	CreditorAccountAdditionalID interface{} `json:"creditor_account_additional_identification"`
	ExchangeRate                interface{} `json:"exchange_rate"`
	Note                        interface{} `json:"note"`
	TransactionID               string      `json:"transaction_id"`
}

// GetAccountTransactions fetches transactions for a specific account
func (c *Client) GetAccountTransactions(ctx context.Context, jwtToken, accountUID, fromDate, toDate string) (*TransactionsResponse, error) {
	url := fmt.Sprintf("%s/accounts/%s/transactions?date_from=%s&date_to=%s",
		c.BaseURL, accountUID, fromDate, toDate)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+jwtToken)
	req.Header.Set("Content-Type", "application/json")

	if psuHeadersEnabled(c.config) {
		if c.config.PSUIPAddress != "" {
			req.Header.Set("PSU-IP-Address", c.config.PSUIPAddress)
		}
		if c.config.PSUUserAgent != "" {
			req.Header.Set("PSU-User-Agent", c.config.PSUUserAgent)
		}
	}

	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sending request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		code := safeAPIErrorCode(respBody)
		err := apiResponseError(resp.StatusCode, respBody)
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			return nil, fmt.Errorf("%w: %w", ErrRateLimit, err)
		case resp.StatusCode == http.StatusUnauthorized && code == expiredSessionErrorCode:
			return nil, fmt.Errorf("%w: %w", ErrUnauthorized, err)
		default:
			return nil, err
		}
	}

	var transactions TransactionsResponse
	if err := json.Unmarshal(respBody, &transactions); err != nil {
		return nil, fmt.Errorf("parsing response: %w", err)
	}

	return &transactions, nil
}

// apiResponseError reports only the HTTP status and a documented provider code.
func apiResponseError(statusCode int, body []byte) error {
	if code := safeAPIErrorCode(body); code != "" {
		return fmt.Errorf("API returned status %d: %s", statusCode, code)
	}
	return fmt.Errorf("API returned status %d", statusCode)
}

// safeAPIErrorCode retains only documented codes, since arbitrary response
// fields can contain credentials or financial data, even in the error field.
// https://enablebanking.com/docs/api/reference/#errorcode
func safeAPIErrorCode(body []byte) string {
	var response apiErrorResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return ""
	}
	switch response.Error {
	case "ACCESS_DENIED",
		"ACCOUNT_DOES_NOT_EXIST",
		"ALREADY_AUTHORIZED",
		"ASPSP_ACCOUNT_NOT_ACCESSIBLE",
		"ASPSP_ERROR",
		"ASPSP_PAYMENT_NOT_ACCESSIBLE",
		"ASPSP_PSU_ACTION_REQUIRED",
		"ASPSP_RATE_LIMIT_EXCEEDED",
		"ASPSP_TIMEOUT",
		"AUTHORIZATION_NOT_PROVIDED",
		"CLOSED_SESSION",
		"DATE_FROM_IN_FUTURE",
		"DATE_TO_WITHOUT_DATE_FROM",
		"EXPIRED_AUTHORIZATION_CODE",
		"EXPIRED_SESSION",
		"INVALID_ACCOUNT_ID",
		"INVALID_HOST",
		"INVALID_PAYMENT",
		"NO_ACCOUNTS_ADDED",
		"PAYMENT_LIMIT_EXCEEDED",
		"PAYMENT_NOT_AUTHORIZED",
		"PAYMENT_NOT_FINALIZED",
		"PAYMENT_NOT_FOUND",
		"PAYMENT_SUBMISSION_NOT_DEFERRED",
		"PAYMENT_SUBMISSION_NOT_SUPPORTED",
		"PSU_HEADER_INVALID",
		"PSU_HEADER_NOT_PROVIDED",
		"REDIRECT_URI_NOT_ALLOWED",
		"REVOKED_SESSION",
		"SESSION_DOES_NOT_EXIST",
		"TRANSACTION_DOES_NOT_EXIST",
		"UNAUTHORIZED_ACCESS",
		"UNAUTHORIZED_IP",
		"UNTRUSTED_PAYMENT_PARTY",
		"WEBHOOK_URI_NOT_ALLOWED",
		"WRONG_ASPSP_PROVIDED",
		"WRONG_AUTHORIZATION_CODE",
		"WRONG_CONTINUATION_KEY",
		"WRONG_CREDENTIALS_PROVIDED",
		"WRONG_DATE_INTERVAL",
		"WRONG_REQUEST_PARAMETERS",
		"WRONG_SESSION_STATUS",
		"WRONG_TRANSACTIONS_PERIOD":
		return response.Error
	default:
		return ""
	}
}

// Reader represents an EnableBanking reader instance
type Reader struct {
	Config Config
	Auth   Auth
	Client *Client
	logger *slog.Logger
	// bulkFn and afterFn let runner tests exercise the production loop without
	// making network requests or waiting on wall-clock timers.
	bulkFn  func(context.Context) ([]ynabber.Transaction, error)
	afterFn func(time.Duration) <-chan time.Time
	// retryDelay overrides the default backoff between retries.
	// Zero means use retryBaseDelay. Set in tests to keep them fast.
	retryDelay time.Duration
	// churn logs transaction IDs that appear or disappear between fetches.
	// Nil in tests that build a Reader literal, which disables the logging.
	churn *idChurnTracker
}

// NewReader returns a new EnableBanking reader
func NewReader(logger *slog.Logger, dataDir string) (Reader, error) {
	logger = logger.With("reader", "enablebanking")

	// Load and validate config
	cfg := Config{}
	if err := loadEnvConfig(&cfg); err != nil {
		return Reader{}, fmt.Errorf("loading config: %w", err)
	}

	if cfg.SessionFile == "" {
		cfg.SessionFile = filepath.Join(dataDir, defaultSessionFile(cfg.ASPSP, cfg.Country))
	}

	logger.Debug("config loaded", "aspsp", cfg.ASPSP, "country", cfg.Country)

	discoverIPAddress := func(ctx context.Context) (string, error) {
		client := &http.Client{Timeout: publicIPAddressTimeout}
		return discoverPublicIPAddress(ctx, client, publicIPAddressURL)
	}
	if err := resolvePSUIPAddress(context.Background(), &cfg, discoverIPAddress); err != nil {
		return Reader{}, fmt.Errorf("resolving PSU IP address: %w", err)
	}

	auth := NewAuth(cfg, logger)
	client := NewClient(cfg, logger)

	return Reader{
		Config: cfg,
		Auth:   auth,
		Client: client,
		logger: logger,
		churn:  newIDChurnTracker(),
	}, nil
}

// String returns the reader name
func (r Reader) String() string {
	return "enablebanking"
}

// Bulk fetches all accounts and their transactions
func (r Reader) Bulk(ctx context.Context) ([]ynabber.Transaction, error) {
	session, authorized, err := r.Auth.acquireSession(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting session: %w", err)
	}

	results, err := r.fetchSessionTransactions(ctx, session)
	if !errors.Is(err, ErrUnauthorized) {
		return results, err
	}
	if authorized {
		return nil, r.rejectedNewSessionError(err)
	}

	r.logger.Info("session rejected by API; initiating new authorization")
	replacement, reauthErr := r.Auth.reauthorize(ctx)
	if reauthErr != nil {
		return nil, fmt.Errorf("reauthorizing rejected session: %w", reauthErr)
	}

	results, err = r.fetchSessionTransactions(ctx, replacement)
	if !errors.Is(err, ErrUnauthorized) {
		return results, err
	}

	return nil, r.rejectedNewSessionError(err)
}

// rejectedNewSessionError invalidates credentials that failed immediately
// after authorization. ErrSessionExpired remains available to the runner even
// when invalidation also fails.
func (r Reader) rejectedNewSessionError(fetchErr error) error {
	sessionErr := fmt.Errorf("%w: newly authorized session rejected by API: %w", ErrSessionExpired, fetchErr)
	if invalidateErr := r.Auth.invalidateSession(); invalidateErr != nil {
		return fmt.Errorf("%w; discarding rejected session: %w", sessionErr, invalidateErr)
	}
	return sessionErr
}

// fetchSessionTransactions fetches and maps every account in one authorized
// session. It returns no partial batch when an account request fails.
func (r Reader) fetchSessionTransactions(ctx context.Context, session Session) ([]ynabber.Transaction, error) {
	if len(session.Accounts) == 0 {
		return nil, fmt.Errorf("no accounts found in session")
	}

	internallog.Trace(r.logger, "session", "data", session)
	r.logger.Info("loaded session", "accounts", len(session.Accounts))

	var results []ynabber.Transaction
	fromDate := time.Time(r.Config.FromDate).Format(dateFormat)
	toDateTime, err := r.Config.GetToDate()
	if err != nil {
		return nil, fmt.Errorf("getting to date: %w", err)
	}
	toDate := toDateTime.Format(dateFormat)

	for i, account := range session.Accounts {
		accountLogger := r.logger.With(
			"account", accountIdentifierForLog(account),
			"account_index", i,
		)
		internallog.Trace(accountLogger, "stable id", "stable_id", account.StableID())

		// Warn when the session file predates the account_id fix (issue #152).
		// In that case StableID() falls back to the session-scoped UID, which
		// won't match any YNAB_ACCOUNTMAP key and transactions will be dropped.
		if account.AccountID.IBAN == "" && account.AccountID.Other.Identification == "" {
			accountLogger.Warn("account has no stable ID (IBAN/BBAN/CPAN) — " +
				"delete the session file and re-authorize to fix YNAB_ACCOUNTMAP matching")
		}

		txResp, err := r.Client.GetAccountTransactions(ctx, session.AuthToken, account.UID, fromDate, toDate)
		if err != nil {
			return nil, fmt.Errorf("fetching transactions for account %q: %w", accountIdentifierForLog(account), err)
		}

		internallog.Trace(accountLogger, "transactions", "data", txResp)
		accountLogger.Info("fetched transactions", "booked", len(txResp.Transactions), "pending", len(txResp.Pending))

		// Process booked transactions
		observed := make(map[string]string, len(txResp.Transactions))
		for _, ebTx := range txResp.Transactions {
			tx, err := r.Mapper(account, ebTx)
			if err != nil {
				accountLogger.Debug("skipping transaction", "error", err, "id", ebTx.TransactionID)
				continue
			}

			if tx != nil {
				idSource := transactionIDSource(ebTx)
				if isDNB(r.Config.ASPSP) {
					idSource = "synthetic"
				}
				accountLogger.Debug("mapped transaction",
					"id", tx.ID,
					"id_source", idSource,
					"shape", remittanceShape(ebTx),
				)
				observed[string(tx.ID)] = ebTx.BookingDate
				results = append(results, *tx)
			}
		}
		r.churn.observe(accountLogger, account.StableID(), observed, time.Now())

		// Log progress
		rate := float64(i+1) / float64(len(session.Accounts)) * 100
		accountLogger.Debug("processed", "progress_pct", fmt.Sprintf("%.0f%%", rate))
	}

	r.logger.Info("read transactions", "total", len(results))
	return results, nil
}

// maskIdentifier returns a truncated identifier safe for INFO-level logs,
// showing only the first 4 and last 4 characters (e.g. "NO98...8901").
// This avoids emitting full IBANs or BBANs to log aggregators.
func maskIdentifier(id string) string {
	return internallog.MaskedBankIdentifier(id).String()
}

// accountIdentifierForLog masks bank account numbers but leaves the provider's
// opaque account UID visible when no bank number is available.
func accountIdentifierForLog(account AccountInfo) string {
	if account.AccountID.IBAN != "" {
		return maskIdentifier(account.AccountID.IBAN)
	}
	if account.AccountID.Other.Identification != "" {
		return maskIdentifier(account.AccountID.Other.Identification)
	}
	return account.UID
}

// loadEnvConfig loads config from environment variables using kelseyhightower/envconfig
func loadEnvConfig(cfg *Config) error {
	if err := envconfig.Process("", cfg); err != nil {
		return fmt.Errorf("processing config: %w", err)
	}
	// Fail rather than ignore: the old variable applied to every ASPSP, and
	// silently dropping it would change synthetic IDs and re-import
	// transactions.
	if os.Getenv("ENABLEBANKING_SYN_ID_REGEX") != "" {
		return fmt.Errorf("ENABLEBANKING_SYN_ID_REGEX is no longer supported; rename it to ENABLEBANKING_DNB_SYN_ID_REGEX (it now applies only to DNB)")
	}
	return nil
}

// psuHeadersEnabled reports whether the configuration enables PSU headers.
func psuHeadersEnabled(cfg Config) bool {
	if cfg.PSUHeaders != nil {
		return *cfg.PSUHeaders
	}

	_, enabled := psuHeaderASPSPs[strings.ToLower(strings.TrimSpace(cfg.ASPSP))]
	return enabled
}

// resolvePSUIPAddress discovers the public IP address when active PSU headers
// need one and no address was configured.
func resolvePSUIPAddress(ctx context.Context, cfg *Config, discover func(context.Context) (string, error)) error {
	if !psuHeadersEnabled(*cfg) || cfg.PSUIPAddress != "" {
		return nil
	}

	ipAddress, err := discover(ctx)
	if err != nil {
		return fmt.Errorf("discovering public IP address: %w", err)
	}
	cfg.PSUIPAddress = ipAddress

	return nil
}

// discoverPublicIPAddress returns the public IPv4 or IPv6 address reported by
// endpoint. The response must contain one plain-text IP address.
func discoverPublicIPAddress(ctx context.Context, client *http.Client, endpoint string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Accept", "text/plain")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("sending request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxIPAddressResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("reading response: %w", err)
	}
	if len(body) > maxIPAddressResponseBytes {
		return "", fmt.Errorf("response exceeds %d bytes", maxIPAddressResponseBytes)
	}

	ipAddress, err := netip.ParseAddr(strings.TrimSpace(string(body)))
	if err != nil {
		return "", fmt.Errorf("parsing response as an IP address: %w", err)
	}

	return ipAddress.Unmap().String(), nil
}
