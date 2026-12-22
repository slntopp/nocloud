package billing

import (
	"strings"
	"testing"

	pb "github.com/slntopp/nocloud-proto/billing"
	accpb "github.com/slntopp/nocloud-proto/registry/accounts"
)

func TestResolveInvoiceSupplierAndLogo(t *testing.T) {
	globalConf := InvoicesConf{
		InvoiceFrom: InvoiceFromFields{Name: "Global Supplier", TaxID: "PL123"},
		LogoURL:     "https://support.pl/logo.png",
	}

	t.Run("custom group overrides supplier and logo", func(t *testing.T) {
		group := &accpb.AccountGroup{
			HasOwnInvoiceBase: true,
			InvoiceParametersCustom: &accpb.InvoiceParametersCustom{
				InvoiceFromFields: &accpb.InvoiceFromFields{Name: "AlphaDigital", TaxId: "PL999"},
				LogoUrl:           "https://alphadigital.pl/logo.png",
			},
		}
		sup, logo := resolveInvoiceSupplierAndLogo(group, globalConf, "https://env.example/logo.png")
		if sup.Name != "AlphaDigital" || sup.TaxID != "PL999" {
			t.Fatalf("unexpected supplier: %+v", sup)
		}
		if logo != "https://alphadigital.pl/logo.png" {
			t.Fatalf("got logo %q, want group logo", logo)
		}
	})

	t.Run("custom group with empty logo falls back to settings then env", func(t *testing.T) {
		group := &accpb.AccountGroup{
			HasOwnInvoiceBase: true,
			InvoiceParametersCustom: &accpb.InvoiceParametersCustom{
				InvoiceFromFields: &accpb.InvoiceFromFields{Name: "CRM Konsultant"},
				LogoUrl:           "",
			},
		}
		sup, logo := resolveInvoiceSupplierAndLogo(group, globalConf, "https://env.example/logo.png")
		if sup.Name != "CRM Konsultant" {
			t.Fatalf("unexpected supplier: %+v", sup)
		}
		if logo != "https://support.pl/logo.png" {
			t.Fatalf("got logo %q, want settings logo", logo)
		}
	})

	t.Run("legacy placeholder in settings falls back to INVOICE_LOGO_URL env", func(t *testing.T) {
		legacyConf := InvoicesConf{
			InvoiceFrom: InvoiceFromFields{Name: "Global"},
			LogoURL:     legacyInvoiceLogoPlaceholder,
		}
		_, logo := resolveInvoiceSupplierAndLogo(&accpb.AccountGroup{}, legacyConf, "https://global.support.by/logo.png")
		if logo != "https://global.support.by/logo.png" {
			t.Fatalf("got logo %q, want env fallback", logo)
		}
	})

	t.Run("no logo anywhere returns empty string", func(t *testing.T) {
		emptyConf := InvoicesConf{LogoURL: ""}
		_, logo := resolveInvoiceSupplierAndLogo(nil, emptyConf, "")
		if logo != "" {
			t.Fatalf("got logo %q, want empty", logo)
		}
	})
}

func TestGenerateViewInvoiceHTMLLogo(t *testing.T) {
	inv := &pb.Invoice{
		Uuid:     "inv-1",
		Number:   "1/2026",
		Status:   pb.BillingStatus_UNPAID,
		Currency: &pb.Currency{Id: 1, Code: "PLN"},
	}

	withLogo := generateViewInvoiceHTML(inv, nil, InvoiceFromFields{}, InvoiceFromFields{}, "https://support.pl/logo.png", "pl", true, true, false)
	if !strings.Contains(withLogo, `<img src="https://support.pl/logo.png" alt="Logo" />`) {
		t.Fatal("expected img tag with provided logoURL")
	}

	withoutLogo := generateViewInvoiceHTML(inv, nil, InvoiceFromFields{}, InvoiceFromFields{}, "", "pl", true, true, false)
	if strings.Contains(withoutLogo, "<img") {
		t.Fatal("did not expect empty img tag when logoURL is empty")
	}
}
