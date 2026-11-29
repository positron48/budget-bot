package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReceiptProviderUsesImageAndRetriesTemporaryStatus(t *testing.T) {
	photo := []byte{0xff, 0xd8, 0xff, 0xe0, 0, 0}
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var req struct {
			Model    string
			Messages []json.RawMessage
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid JSON")
			return
		}
		if req.Model != "vision" || len(req.Messages) != 2 {
			t.Error("missing model or messages")
			return
		}
		var user struct {
			Content []struct {
				Text     string
				ImageURL struct{ URL string } `json:"image_url"`
			}
		}
		if json.Unmarshal(req.Messages[1], &user) != nil || len(user.Content) != 2 {
			t.Error("missing image content")
			return
		}
		if user.Content[1].ImageURL.URL != "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(photo) {
			t.Error("image mismatch")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": `{"is_receipt":true,"total":"12.34","currency_marks":["€"]}`}}}})
	}))
	defer srv.Close()
	c := NewOpenRouterClient(srv.URL, "test", "vision", 2*time.Second)
	r, err := c.ReadReceipt(context.Background(), photo, []string{"Food"})
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.True(t, r.IsReceipt)
	require.Equal(t, "12.34", r.Total)
	require.Equal(t, []string{"€"}, r.CurrencyMarks)
}
