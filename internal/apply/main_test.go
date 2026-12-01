package apply_test

import (
	"os"
	"testing"

	"github.com/mononendev/gtd-review/internal/db/dbtest"
)

func TestMain(m *testing.M) { os.Exit(dbtest.Run(m)) }
