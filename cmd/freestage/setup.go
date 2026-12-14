package main

import (
	"log/slog"

	"freestage/internal/auth"
	"freestage/internal/config"
)

// openSetup returns the code that unlocks /setup while the site has no owner.
// An operator's code (FREESTAGE_SETUP_CODE) travels in the claim link they
// send, so only the setup page's address is logged; a generated code is
// printed, since the log is the only place the person running the server
// sees it.
func openSetup(cfg *config.Config, log *slog.Logger) string {
	if cfg.SetupCode != "" {
		log.Warn("no owner account yet — open the setup page with the code from your setup link", "url", cfg.URL("/setup"))
		return cfg.SetupCode
	}
	code := auth.NewCode(8)
	log.Warn("no owner account yet — open the site and use this setup code", "url", cfg.URL("/setup"), "code", code)
	return code
}
