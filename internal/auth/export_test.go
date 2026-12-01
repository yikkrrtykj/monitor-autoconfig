package auth

// SetLoginHook installs a test hook on s (see Service.loginHook).
func SetLoginHook(s *Service, hook func(stage string)) { s.loginHook = hook }

// AccountInflight reports reserved, unfinished attempts for a known user.
func AccountInflight(s *Service, username string) int { return s.guard.inflightFor(username, true) }
