package main

import "testing"

// Every employee has a login, so each ERP tier allows as many users as employees.
func TestERPUsersMatchEmployees(t *testing.T) {
	for tier, want := range map[int]int{1: 25, 2: 75, 3: 200, 4: -1} {
		l := erpSuiteLimits(tier)
		if l["max_employees"] != want || l["max_users"] != want {
			t.Errorf("ERP tier %d: employees %v, users %v, want both %d", tier, l["max_employees"], l["max_users"], want)
		}
	}
}
