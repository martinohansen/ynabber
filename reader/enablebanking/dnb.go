package enablebanking

import (
	"strings"

	"github.com/martinohansen/ynabber"
)

// isDNB reports whether aspsp is DNB. ASPSP names are matched
// case-insensitively, as configured in ENABLEBANKING_ASPSP.
func isDNB(aspsp string) bool {
	return strings.EqualFold(strings.TrimSpace(aspsp), "DNB")
}

// dnbMapper always uses the synthetic transaction ID for DNB, ignoring
// entry_reference and reference_number. DNB changes the remittance text after
// booking (e.g. "Giro 5924, ..." becomes "Giro, ..."), and the same transaction
// can later arrive with a reference_number. Either change would create a new
// Ynab transaction, so the remittance is hashed with DNB_SYN_ID_REGEX removed
// and bare reference elements dropped.
func (r Reader) dnbMapper(account AccountInfo, tx EBTransaction) (*ynabber.Transaction, error) {
	transaction, err := r.defaultMapper(account, tx)
	if err != nil {
		return nil, err
	}
	if transaction == nil {
		return nil, nil
	}

	hashTx := tx
	hashTx.RemittanceInformation = dropBareReferenceElements(tx.RemittanceInformation)
	transaction.ID = ynabber.ID(syntheticTransactionIDWithRegex(hashTx, r.Config.DNBSynIDRegex))
	return transaction, nil
}

// dropBareReferenceElements removes digits-only remittance elements when text
// elements remain. DNB sends some Giro Efaktura payments as
// ["<digits>", "Giro, X, Efaktura"] and others as ["Giro, X, Efaktura"]. Both
// show the same payee and memo, so they must hash to the same ID. A remittance
// with no text elements is returned unchanged.
func dropBareReferenceElements(values []string) []string {
	hasText := false
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" && !isDigitsOnly(trimmed) {
			hasText = true
			break
		}
	}
	if !hasText {
		return values
	}

	kept := make([]string, 0, len(values))
	for _, value := range values {
		if isDigitsOnly(strings.TrimSpace(value)) {
			continue
		}
		kept = append(kept, value)
	}
	return kept
}
