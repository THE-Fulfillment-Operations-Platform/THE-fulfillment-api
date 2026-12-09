package database

import (
	"testing"

	"the-fulfillment/backend/internal/config"
)

func TestDialector_PlanCacheMode(t *testing.T) {
	base := config.Config{DBHost: "127.0.0.1", DBPort: "5432", DBUser: "u", DBPassword: "p", DBName: "d", DBSSLMode: "disable"}
	for _, mode := range []string{"", "auto", "force_custom_plan", "force_generic_plan"} {
		c := base
		c.DBPlanCacheMode = mode
		if _, err := dialector(&c); err != nil {
			t.Errorf("mode %q: unexpected error %v", mode, err)
		}
	}
	c := base
	c.DBPlanCacheMode = "custom; DROP TABLE x"
	if _, err := dialector(&c); err == nil {
		t.Error("an invalid mode must be rejected (it is spliced into a SET statement)")
	}
}
