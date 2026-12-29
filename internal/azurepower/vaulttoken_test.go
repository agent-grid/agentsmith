package azurepower

import (
	"context"
	"testing"
	"time"
)

// The two resources never get each other's token.
func TestVaultTokenIsItsOwn(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	management, failure := c.bearer(ctx, "")
	if failure != nil {
		t.Fatal(failure)
	}
	f.quiet()
	f.scope = "https://vault.azure.net/.default"
	f.mu.Unlock()
	vault, err := c.VaultToken(ctx, "")
	if err != nil || vault == "" || vault == management {
		t.Fatalf("the vault got the management token: %v", err)
	}
	if same, err := c.ManagementToken(ctx, ""); err != nil || same != management {
		t.Fatalf("not the management token: %v", err)
	}
	if again, err := c.VaultToken(ctx, ""); err != nil || again != vault {
		t.Fatalf("not kept: %v", err)
	}
	if renewed, err := c.VaultToken(ctx, vault); err != nil || renewed == vault {
		t.Fatalf("a refused token was used again: %v", err)
	}
	if kept, failure := c.bearer(ctx, ""); failure != nil || kept != management {
		t.Fatal("the management token was lost")
	}
	f.setNow(testNow.Add(400 * 24 * time.Hour))
	before := f.tokens()
	if _, err := c.VaultToken(ctx, ""); err == nil || f.tokens() != before {
		t.Fatalf("an expired certificate was used: %v", err)
	}
}
