package exchange

import (
	"net/http"
	"os"
	"time"

	binance "github.com/binance/binance-connector-go"
)

var (
	APIKey    string = os.Getenv("BINANCE_API_KEY")
	SecretKey string = os.Getenv("BINANCE_SECRET_KEY")
	BaseURL   string = "https://api1.binance.com"
)

// httpClient bounds every request. The connector defaults to a client without
// timeout, so one stalled connection would freeze stop-loss monitoring forever.
var httpClient = &http.Client{Timeout: 15 * time.Second}

// NewClient returns a Binance client for the configured account and endpoint.
func NewClient() *binance.Client {
	client := binance.NewClient(APIKey, SecretKey, BaseURL)
	client.HTTPClient = httpClient
	return client
}
