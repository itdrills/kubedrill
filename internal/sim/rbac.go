package sim

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/itdrills/kubedrill/internal/registry"
)

var (
	gvrRoles               = rbacv1.SchemeGroupVersion.WithResource("roles")
	gvrRoleBindings        = rbacv1.SchemeGroupVersion.WithResource("rolebindings")
	gvrClusterRoles        = rbacv1.SchemeGroupVersion.WithResource("clusterroles")
	gvrClusterRoleBindings = rbacv1.SchemeGroupVersion.WithResource("clusterrolebindings")
)

// defaultRBAC is the upstream RBAC bootstrap policy (Apache-2.0, unmodified
// content, see scripts/update-openapi.sh).
//
//go:embed defaults/rbac.json.gz
var defaultRBAC []byte

func (c *Cluster) ensureRBAC() {
	if _, err := c.Store.Get(gvrClusterRoles, "", "cluster-admin"); err == nil || c.st.Extra["rbac"] != "" {
		return
	}
	c.st.Extra["rbac"] = "installed"
	zr, err := gzip.NewReader(bytes.NewReader(defaultRBAC))
	if err != nil {
		panic(err)
	}
	var items []json.RawMessage
	if err := json.NewDecoder(zr).Decode(&items); err != nil {
		panic(err)
	}
	for _, raw := range items {
		r, obj, err := registry.Decode(raw)
		if err != nil {
			panic(fmt.Sprintf("default RBAC: %v", err))
		}
		_, _ = c.create(r, obj, false)
	}
}

// User identifies who sends a request.
type User struct {
	Name   string
	UID    string
	Groups []string
	Extra  map[string][]string
}

// Admin is the user of the admin kubeconfig, as created by kubeadm.
func Admin() User {
	return User{Name: "kubernetes-admin", Groups: []string{"kubeadm:cluster-admins", "system:authenticated"}}
}

// ServiceAccountUser returns the user a service account token stands for.
func ServiceAccountUser(ns, name string) User {
	return User{Name: "system:serviceaccount:" + ns + ":" + name, Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + ns, "system:authenticated"}}
}

// Attributes describe a request for authorization.
type Attributes struct {
	Verb, Namespace, Group, Resource, Subresource, Name string
	// Path is set for non-resource requests.
	Path string
}

func subjectMatches(s rbacv1.Subject, u User, bindingNS string) bool {
	switch s.Kind {
	case rbacv1.UserKind:
		return s.Name == u.Name
	case rbacv1.GroupKind:
		return slices.Contains(u.Groups, s.Name)
	case rbacv1.ServiceAccountKind:
		ns := s.Namespace
		if ns == "" {
			ns = bindingNS
		}
		return u.Name == "system:serviceaccount:"+ns+":"+s.Name
	}
	return false
}

func (c *Cluster) roleRules(ref rbacv1.RoleRef, ns string) []rbacv1.PolicyRule {
	if ref.Kind == "ClusterRole" {
		if o, err := c.Store.Get(gvrClusterRoles, "", ref.Name); err == nil {
			return o.(*rbacv1.ClusterRole).Rules
		}
		return nil
	}
	if o, err := c.Store.Get(gvrRoles, ns, ref.Name); err == nil {
		return o.(*rbacv1.Role).Rules
	}
	return nil
}

// visitRules calls fn for every rule that applies to u in a namespace ("" for
// cluster scope) until fn returns false.
func (c *Cluster) visitRules(u User, ns string, fn func(why string, r rbacv1.PolicyRule) bool) {
	if slices.Contains(u.Groups, "system:masters") {
		if !fn("", rbacv1.PolicyRule{Verbs: []string{"*"}, APIGroups: []string{"*"}, Resources: []string{"*"}}) ||
			!fn("", rbacv1.PolicyRule{Verbs: []string{"*"}, NonResourceURLs: []string{"*"}}) {
			return
		}
	}
	for _, b := range listTyped[*rbacv1.ClusterRoleBinding](c, gvrClusterRoleBindings, "") {
		for _, s := range b.Subjects {
			if !subjectMatches(s, u, "") {
				continue
			}
			for _, r := range c.roleRules(b.RoleRef, "") {
				if !fn(fmt.Sprintf("RBAC: allowed by ClusterRoleBinding %q of %s %q to %s", b.Name, b.RoleRef.Kind, b.RoleRef.Name, subjectString(s, "")), r) {
					return
				}
			}
			break
		}
	}
	if ns == "" {
		return
	}
	for _, b := range listTyped[*rbacv1.RoleBinding](c, gvrRoleBindings, ns) {
		for _, s := range b.Subjects {
			if !subjectMatches(s, u, ns) {
				continue
			}
			for _, r := range c.roleRules(b.RoleRef, ns) {
				if !fn(fmt.Sprintf("RBAC: allowed by RoleBinding \"%s/%s\" of %s %q to %s", b.Name, ns, b.RoleRef.Kind, b.RoleRef.Name, subjectString(s, ns)), r) {
					return
				}
			}
			break
		}
	}
}

func subjectString(s rbacv1.Subject, ns string) string {
	if s.Kind == rbacv1.ServiceAccountKind {
		if s.Namespace != "" {
			ns = s.Namespace
		}
		return fmt.Sprintf("%s %q", s.Kind, s.Name+"/"+ns)
	}
	return fmt.Sprintf("%s %q", s.Kind, s.Name)
}

func ruleAllows(r rbacv1.PolicyRule, a Attributes) bool {
	has := func(list []string, v string) bool { return slices.Contains(list, "*") || slices.Contains(list, v) }
	if !has(r.Verbs, a.Verb) {
		return false
	}
	if a.Path != "" {
		return slices.ContainsFunc(r.NonResourceURLs, func(p string) bool {
			return p == "*" || p == a.Path || strings.HasSuffix(p, "*") && strings.HasPrefix(a.Path, strings.TrimSuffix(p, "*"))
		})
	}
	name := a.Resource
	if a.Subresource != "" {
		name += "/" + a.Subresource
	}
	return has(r.APIGroups, a.Group) &&
		(has(r.Resources, name) || a.Subresource != "" && slices.Contains(r.Resources, "*/"+a.Subresource)) &&
		(len(r.ResourceNames) == 0 || slices.Contains(r.ResourceNames, a.Name))
}

// authorize evaluates RBAC for a request.
func (c *Cluster) authorize(u User, a Attributes) (allowed bool, reason string) {
	c.visitRules(u, a.Namespace, func(why string, r rbacv1.PolicyRule) bool {
		if ruleAllows(r, a) {
			allowed, reason = true, why
		}
		return !allowed
	})
	return allowed, reason
}

// rulesFor returns all rules that apply to a user in a namespace.
func (c *Cluster) rulesFor(u User, ns string) []rbacv1.PolicyRule {
	var out []rbacv1.PolicyRule
	c.visitRules(u, ns, func(_ string, r rbacv1.PolicyRule) bool {
		out = append(out, r)
		return true
	})
	return out
}

// Allowed evaluates RBAC for a request, with locking.
func (c *Cluster) Allowed(u User, a Attributes) (bool, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.authorize(u, a)
}

// Rules returns all rules that apply to a user, with locking.
func (c *Cluster) Rules(u User, ns string) []rbacv1.PolicyRule {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rulesFor(u, ns)
}

// syncAggregatedRoles fills ClusterRoles that have an aggregationRule.
func (c *Cluster) syncAggregatedRoles() {
	roles := listTyped[*rbacv1.ClusterRole](c, gvrClusterRoles, "")
	for _, cr := range roles {
		if cr.AggregationRule == nil {
			continue
		}
		var rules []rbacv1.PolicyRule
		for _, sel := range cr.AggregationRule.ClusterRoleSelectors {
			s, err := metav1.LabelSelectorAsSelector(&sel)
			if err != nil {
				continue
			}
			for _, o := range roles {
				if o.Name == cr.Name || !s.Matches(labels.Set(o.Labels)) {
					continue
				}
				for _, r := range o.Rules {
					if !slices.ContainsFunc(rules, func(x rbacv1.PolicyRule) bool { return reflect.DeepEqual(x, r) }) {
						rules = append(rules, r)
					}
				}
			}
		}
		if !reflect.DeepEqual(rules, cr.Rules) {
			cr.Rules = rules
			_, _ = c.Store.Update(gvrClusterRoles, cr)
		}
	}
}
