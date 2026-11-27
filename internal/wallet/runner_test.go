package wallet

import "testing"

func TestDeriveAddress(t *testing.T) {
	// Standard BIP39 test vector, path m/44'/60'/0'/0/0.
	const mnemonic = "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	const want = "0x9858EfFD232B4033E47d90003D41EC34EcaEda94"

	got, err := deriveAddress(mnemonic)
	if err != nil {
		t.Fatalf("deriveAddress returned error: %v", err)
	}
	if got != want {
		t.Fatalf("deriveAddress = %s, want %s", got, want)
	}

	if _, err := deriveAddress("not a valid mnemonic"); err == nil {
		t.Fatal("deriveAddress accepted invalid mnemonic, want error")
	}
}
