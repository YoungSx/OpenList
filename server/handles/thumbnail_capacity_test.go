package handles

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/gin-gonic/gin"
)

func TestThumbnailCapacityError(t *testing.T) {
	err := fmt.Errorf("%w: thumbnail devices are busy", errs.TemporaryCapacity)
	for _, request := range []struct {
		query string
		want  bool
	}{
		{query: "?type=thumb", want: true},
		{query: "?type=download"},
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodGet, "/d/movie.mp4"+request.query, nil)
		if handled := thumbnailCapacityError(c, err); handled != request.want {
			t.Fatalf("%s: handled = %t, want %t", request.query, handled, request.want)
		}
		if request.want && (recorder.Code != http.StatusServiceUnavailable ||
			recorder.Header().Get("Retry-After") == "" ||
			recorder.Header().Get("Cache-Control") != "no-store") {
			t.Fatalf("unexpected busy response: %d, %v", recorder.Code, recorder.Header())
		}
	}
}
