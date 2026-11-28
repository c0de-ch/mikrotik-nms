package centraljobs

import (
	"os"
	"testing"

	"github.com/mikrotik-nms/backend/internal/database/queries"
)

// The tests create devices without an encryption key, as the other packages'
// tests do.
func TestMain(m *testing.M) {
	queries.AllowPlaintextSecrets(true)
	os.Exit(m.Run())
}
