package models

import (
	"sort"
	"testing"
)

func TestRoleCanHaveSite(t *testing.T) {
	for _, r := range AllRoles {
		want := r != RoleOwner && r != RoleAdmin && r != RoleTechnician && r != RoleSeller
		if got := RoleCanHaveSite(r); got != want {
			t.Errorf("RoleCanHaveSite(%s) = %v, muốn %v", r, got, want)
		}
	}
}

func TestUserSite(t *testing.T) {
	cases := []struct {
		role   Role
		stored string
		want   string
	}{
		{RoleProduction, "", ""},
		{RoleProduction, "hn ", "HN"},
		{RoleQC, "BG", "BG"},
		// Vai trò không gán được nơi: luôn không giới hạn.
		{RoleAdmin, "HN", ""},
		{RoleOwner, "HN", ""},
		{RoleTechnician, "HN", ""},
		{RoleSeller, "HN", ""},
		// Mã lạ trong DB vẫn là bị giới hạn (vào một nơi không có batch nào), không
		// bao giờ nới thành "thấy tất cả".
		{RoleOps, "XX", "XX"},
	}
	for _, c := range cases {
		if got := UserSite(c.role, c.stored); got != c.want {
			t.Errorf("UserSite(%s, %q) = %q, muốn %q", c.role, c.stored, got, c.want)
		}
	}
}

func TestEffectivePermsForUser(t *testing.T) {
	// Tài khoản cũ (không gán nơi): y như EffectivePerms.
	for _, r := range AllRoles {
		u := &User{Role: r}
		a, b := EffectivePermsForUser(u), EffectivePerms(r, nil)
		sort.Strings(a)
		sort.Strings(b)
		if len(a) != len(b) {
			t.Fatalf("%s: %v != %v", r, a, b)
		}
		for i := range a {
			if a[i] != b[i] {
				t.Fatalf("%s: %v != %v", r, a, b)
			}
		}
	}
	// OPS bị giới hạn: chỉ còn quyền trong danh sách cho phép, và đúng phần giao.
	u := &User{Role: RoleOps, ProductionSite: SiteHN}
	got := map[string]bool{}
	for _, p := range EffectivePermsForUser(u) {
		if !SiteAllowedPerm(p) {
			t.Errorf("OPS HN còn %s", p)
		}
		got[p] = true
	}
	for _, p := range []string{View(FeatBatches), Manage(FeatProduction), Manage(FeatQC), Manage(FeatShipQueue), View(FeatOrders)} {
		if !got[p] {
			t.Errorf("OPS HN thiếu %s", p)
		}
	}
	for _, p := range []string{Manage(FeatOrders), Manage(FeatBatches), Manage(FeatImport), View(FeatDesign), Manage(FeatNotes), View(FeatCS)} {
		if got[p] {
			t.Errorf("OPS HN không được còn %s", p)
		}
	}
	// Tick tuỳ chỉnh: chỉ giữ phần giao, không thêm gì.
	u = &User{Role: RoleQC, ProductionSite: SiteHN, Permissions: PermList{View(FeatQC), Manage(FeatImport)}}
	if p := EffectivePermsForUser(u); len(p) != 1 || p[0] != View(FeatQC) {
		t.Errorf("QC HN tick tuỳ chỉnh: %v, muốn [qc.view]", p)
	}
	// Access mang nơi + quyền đã giao.
	a := NewAccess(&User{Role: RoleProduction, ProductionSite: "hn"})
	if a.Site != SiteHN || a.Can(View(FeatNotes)) || !a.Can(Manage(FeatProduction)) {
		t.Errorf("NewAccess PRODUCTION HN: site=%q notes=%v prod=%v", a.Site, a.Can(View(FeatNotes)), a.Can(Manage(FeatProduction)))
	}
	if a := NewAccess(&User{Role: RoleAdmin, ProductionSite: "HN"}); a.Site != "" {
		t.Errorf("ADMIN có nơi trong DB vẫn phải không giới hạn: %q", a.Site)
	}
}
