package authz

import (
	"fmt"
	"maps"
	"slices"
	"sync/atomic"

	"github.com/casbin/casbin/v2/rbac"
)

// MaxTreeDepth is the number of levels a Tree may have.
const MaxTreeDepth = 32

const exactSuffix = "!"

// ExactDomain is the domain to grant a role in when it is to be valid in d and
// not in the domains below d. It has a meaning only with WithAncestors.
func ExactDomain(d Domain) Domain { return d + exactSuffix }

// Tree holds which domain is below which. The application fills it with Replace,
// at the start and after every change. The zero value is an empty tree, and all
// methods may be called concurrently.
type Tree struct {
	parents atomic.Pointer[map[string]string]
}

// Replace swaps the whole tree. parents maps a domain to the one above it; a
// root is absent or maps to "". On an error, for a cycle or a tree deeper than
// MaxTreeDepth, the old tree stays.
func (t *Tree) Replace(parents map[string]string) error {
	parents = maps.Clone(parents)
	for node := range parents {
		levels := 1
		for p := parents[node]; p != ""; p = parents[p] {
			if levels++; levels > MaxTreeDepth {
				return fmt.Errorf("authz: %q is in a cycle or more than %d levels deep", node, MaxTreeDepth)
			}
		}
	}
	t.parents.Store(&parents)
	return nil
}

// Ancestors returns the domains above domain, nearest first. A domain that the
// tree does not have has none.
func (t *Tree) Ancestors(domain string) []string {
	parents := t.parents.Load()
	if parents == nil {
		return nil
	}
	var up []string
	for p := (*parents)[domain]; p != ""; p = (*parents)[p] {
		up = append(up, p)
	}
	return up
}

// IsAncestorOrSelf reports whether domain is ancestor or below it.
func (t *Tree) IsAncestorOrSelf(ancestor, domain string) bool {
	return ancestor == domain || slices.Contains(t.Ancestors(domain), ancestor)
}

// treeRoleManager answers HasLink from the roles granted in a domain and in the
// ones above it.
//
// Casbin's own way, a domain matching function, copies links from one domain to
// another. That hands a grant in ExactDomain("a") on to the domains below "a",
// and takes a role away from a domain when the same role is revoked above it.
type treeRoleManager struct {
	rbac.RoleManager
	ancestors func(domain string) []string
	// roles holds the direct roles by domain and name. The enforcer asks HasLink
	// once per role in the policy, and GetRoles is too slow for that.
	roles map[string]map[string][]string
}

// The enforcer changes links with the next three methods only, under its write
// lock, and calls HasLink under its read lock.

func (m *treeRoleManager) Clear() error {
	m.roles = nil
	return m.RoleManager.Clear()
}

func (m *treeRoleManager) AddLink(name, role string, domain ...string) error {
	if err := m.RoleManager.AddLink(name, role, domain...); err != nil {
		return err
	}
	return m.copyRoles(name, domain)
}

func (m *treeRoleManager) DeleteLink(name, role string, domain ...string) error {
	if err := m.RoleManager.DeleteLink(name, role, domain...); err != nil {
		return err
	}
	return m.copyRoles(name, domain)
}

func (m *treeRoleManager) copyRoles(name string, domain []string) error {
	if len(domain) != 1 {
		return nil // HasLink leaves these to the RoleManager
	}
	roles, err := m.GetRoles(name, domain...)
	if err != nil {
		return err
	}
	if m.roles == nil {
		m.roles = map[string]map[string][]string{}
	}
	if m.roles[domain[0]] == nil {
		m.roles[domain[0]] = map[string][]string{}
	}
	m.roles[domain[0]][name] = roles
	return nil
}

// HasLink reports whether name is role or has it in domain, directly or through
// other roles. Nobody has a role in the domain "", which stands for a caller
// without a tenant.
func (m *treeRoleManager) HasLink(name, role string, domain ...string) (bool, error) {
	if name == role || len(domain) != 1 {
		return m.RoleManager.HasLink(name, role, domain...)
	}
	d := domain[0]
	if d == "" {
		return false, nil
	}
	domains := append([]string{d, d + exactSuffix, string(CrossTenantDomain)}, m.ancestors(d)...)

	names := []string{name}
	for i := 0; i < len(names); i++ {
		for _, d := range domains {
			for _, r := range m.roles[d][names[i]] {
				if r == role {
					return true, nil
				}
				if !slices.Contains(names, r) {
					names = append(names, r)
				}
			}
		}
	}
	return false, nil
}
