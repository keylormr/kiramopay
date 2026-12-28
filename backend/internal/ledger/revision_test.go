package ledger

import (
	"errors"
	"testing"
)

// La regla del circuito de revision, sin base: quien es de revision ya viene
// identificado. Las pruebas contra la base estan en internal/revision.
func TestJuzgarCircuito(t *testing.T) {
	const (
		revisora = "7e570000-0000-4000-8000-000000000001"
		contacto = "7e570000-0000-4000-8000-000000000002"
		tienda   = "7e570000-0000-4000-8000-000000000003"
		persona  = "00000000-0000-0000-0000-000000000001"
		comercio = "00000000-0000-0000-0000-0000000000c1"
	)
	marcadas := map[Account]bool{
		{UserID: revisora}: true, {UserID: contacto}: true, {MerchantID: tienda}: true,
	}
	pata := func(a Account, lado Side) Entry {
		return Entry{Account: a, Side: lado, AmountMinor: 1_000, Currency: "CRC"}
	}
	asiento := func(paga, recibe Account) *Posting {
		return &Posting{Entries: []Entry{pata(paga, Debit), pata(recibe, Credit)}}
	}
	usuario := func(id string) Account { return Account{UserID: id} }
	sistema := func(c SystemAccountCode) Account { return Account{SystemCode: c} }

	casos := []struct {
		nombre string
		p      *Posting
		quiere error
	}{
		{"de revision a su contacto", asiento(usuario(revisora), usuario(contacto)), nil},
		{"de revision a su comercio", asiento(usuario(revisora), Account{MerchantID: tienda}), nil},
		{"el comercio devuelve", asiento(Account{MerchantID: tienda}, usuario(revisora)), nil},
		{"al deposito en garantia", asiento(usuario(revisora), sistema(SystemEscrowCRC)), nil},
		{"del deposito en garantia", asiento(sistema(SystemEscrowUSD), usuario(contacto)), nil},
		{"a los ahorros", asiento(usuario(revisora), sistema(SystemSavingsCRC)), nil},
		{"de los ahorros", asiento(sistema(SystemSavingsUSD), usuario(revisora)), nil},

		{"de revision a una persona", asiento(usuario(revisora), usuario(persona)), ErrCircuitoDeRevision},
		{"de revision a un comercio", asiento(usuario(revisora), Account{MerchantID: comercio}), ErrCircuitoDeRevision},
		{"del comercio de prueba a una persona", asiento(Account{MerchantID: tienda}, usuario(persona)), ErrCircuitoDeRevision},
		{"de una persona a la de revision", asiento(usuario(persona), usuario(revisora)), ErrCuentaCerrada},
		{"de una persona al comercio de prueba", asiento(usuario(persona), Account{MerchantID: tienda}), ErrCuentaCerrada},
		{"de un comercio a la de revision", asiento(Account{MerchantID: comercio}, usuario(revisora)), ErrCuentaCerrada},

		{"a la reserva", asiento(usuario(revisora), sistema(SystemReserveCRC)), ErrCircuitoDeRevision},
		{"al exterior", asiento(usuario(revisora), sistema(SystemExternalCRC)), ErrCircuitoDeRevision},
		{"a las comisiones", asiento(usuario(revisora), sistema(SystemFeesCRC)), ErrCircuitoDeRevision},
		{"desde el capital", asiento(sistema(SystemCapitalCRC), usuario(revisora)), ErrCircuitoDeRevision},

		{"entre personas no se mete", asiento(usuario(persona), Account{MerchantID: comercio}), nil},
		{"de una persona a la reserva no se mete", asiento(usuario(persona), sistema(SystemReserveCRC)), nil},
	}
	for _, c := range casos {
		t.Run(c.nombre, func(t *testing.T) {
			if err := juzgarCircuito(c.p, soloLasDelAsiento(c.p, marcadas)); !errors.Is(err, c.quiere) {
				t.Fatalf("error = %v, se esperaba %v", err, c.quiere)
			}
		})
	}

	// Una comision pegada a un pago valido tambien saca dinero.
	conComision := asiento(usuario(revisora), Account{MerchantID: tienda})
	conComision.Entries = append(conComision.Entries, pata(sistema(SystemFeesCRC), Credit))
	if err := juzgarCircuito(conComision, marcadas); !errors.Is(err, ErrCircuitoDeRevision) {
		t.Errorf("con comision: error = %v, se esperaba ErrCircuitoDeRevision", err)
	}
	// Y una persona que se cuela en un asiento entre cuentas de revision.
	colada := asiento(usuario(revisora), usuario(contacto))
	colada.Entries = append(colada.Entries, pata(usuario(persona), Credit))
	if err := juzgarCircuito(colada, marcadas); !errors.Is(err, ErrCircuitoDeRevision) {
		t.Errorf("con una persona colada: error = %v, se esperaba ErrCircuitoDeRevision", err)
	}

	// La emision solo le llega a una cuenta de revision, y no toca custodias.
	emision := asiento(sistema(SystemReviewCRC), usuario(revisora))
	emision.EmisionDeRevision = true
	if err := juzgarCircuito(emision, marcadas); err != nil {
		t.Errorf("la emision: error = %v", err)
	}
	// Ni pone a la empresa a respaldar dinero de prueba.
	conCapital := asiento(sistema(SystemReviewCRC), usuario(revisora))
	conCapital.EmisionDeRevision = true
	conCapital.Entries = append(conCapital.Entries, CapitalAReserva("CRC", 1_000)...)
	if err := juzgarCircuito(conCapital, marcadas); err == nil {
		t.Error("la emision pudo tocar el capital y la reserva")
	}
	aPersona := asiento(sistema(SystemReviewCRC), usuario(persona))
	aPersona.EmisionDeRevision = true
	if err := juzgarCircuito(aPersona, nil); err == nil {
		t.Error("se pudo emitir dinero de prueba en la cuenta de una persona")
	}
}

// soloLasDelAsiento imita a la consulta, que devuelve solo las que aparecen.
func soloLasDelAsiento(p *Posting, todas map[Account]bool) map[Account]bool {
	out := map[Account]bool{}
	for _, en := range p.Entries {
		if todas[en.Account] {
			out[en.Account] = true
		}
	}
	return out
}

// Nadie saca dinero de SYSTEM:REVIEW sin declararlo, y declararlo no abre el
// resto de las invariantes del libro.
func TestSoloLaEmisionTocaLaCuentaDeRevision(t *testing.T) {
	p := &Posting{
		Description: "x",
		Entries: []Entry{
			{Account: Account{SystemCode: SystemReviewCRC}, Side: Debit, AmountMinor: 1_000, Currency: "CRC"},
			{Account: Account{UserID: "00000000-0000-0000-0000-000000000001"}, Side: Credit, AmountMinor: 1_000, Currency: "CRC"},
		},
	}
	if err := validatePosting(p); err == nil {
		t.Fatal("un asiento comun pudo tomar dinero de SYSTEM:REVIEW")
	}
	p.EmisionDeRevision = true
	if err := validatePosting(p); err != nil {
		t.Fatalf("la emision declarada: %v", err)
	}
	p.Entries[1].AmountMinor = 999
	if err := validatePosting(p); err == nil {
		t.Fatal("una emision que no cuadra paso la validacion")
	}
}
