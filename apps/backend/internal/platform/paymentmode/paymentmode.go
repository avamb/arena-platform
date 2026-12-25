// Package paymentmode holds the one rule about which payment configuration
// speaks for a payment: one of the same organization, provider and mode (test
// or live) as the configuration the payment was started with. The id of the
// configuration does not matter: keys are replaced.
//
// The mode is payment_intents.provider_mode (migration 0265). A payment
// recorded before it takes the mode its reference names (Stripe's cs_live_ and
// cs_test_). When that says nothing either, a live configuration is believed,
// and a test one only in an organization that never had a live one of the
// provider, deleted ones included.
//
// The rule is SQL, because everything that needs it already reads the payment.
// Every argument is a trusted SQL fragment, never data.
package paymentmode

// SQL is the mode of the payment aliased pi, NULL when it is not known.
func SQL(pi string) string {
	return `COALESCE(` + pi + `.provider_mode, CASE
		WHEN lower(` + pi + `.provider) <> 'stripe' THEN NULL
		WHEN starts_with(` + pi + `.provider_payment_id, 'cs_live_') THEN 'live'
		WHEN starts_with(` + pi + `.provider_payment_id, 'cs_test_') THEN 'test' END)`
}

// AcceptsModeSQL is a boolean: a configuration of the payment's organization
// and provider whose mode is the expression mode speaks for the payment.
func AcceptsModeSQL(pi, mode string) string {
	return `COALESCE(` + SQL(pi) + ` = ` + mode + `, ` + mode + ` = 'live' OR NOT EXISTS (
		SELECT 1 FROM payment_provider_configs live_cfg
		 WHERE live_cfg.org_id = ` + pi + `.org_id AND lower(live_cfg.provider) = lower(` + pi + `.provider)
		   AND live_cfg.mode = 'live'))`
}

// AcceptsConfigSQL is a boolean: the configuration with the id configID (a
// placeholder, for example $4) speaks for the payment aliased pi. false when
// there is no such configuration.
func AcceptsConfigSQL(pi, configID string) string {
	return `EXISTS (SELECT 1 FROM payment_provider_configs own_cfg
		 WHERE own_cfg.id = ` + configID + `::uuid AND own_cfg.org_id = ` + pi + `.org_id
		   AND lower(own_cfg.provider) = lower(` + pi + `.provider)
		   AND ` + AcceptsModeSQL(pi, "own_cfg.mode") + `)`
}
