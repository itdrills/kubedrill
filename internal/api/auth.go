package api

import (
	"context"
	"crypto/subtle"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/itdrills/kubedrill/internal/sim"
)

type ctxKey int

const (
	userKey ctxKey = iota
	recorderKey
)

// WithUser marks the requests of a context as authenticated by the caller.
func WithUser(ctx context.Context, u sim.User) context.Context {
	return context.WithValue(ctx, userKey, u)
}

// Access describes one authorized request for a resource. It tells a caller
// what a command looked at or changed.
type Access struct {
	Verb          string `json:"verb"`
	Group         string `json:"group,omitempty"`
	Resource      string `json:"resource"`
	Subresource   string `json:"subresource,omitempty"`
	Namespace     string `json:"namespace,omitempty"`
	Name          string `json:"name,omitempty"`
	LabelSelector string `json:"labelSelector,omitempty"`
	FieldSelector string `json:"fieldSelector,omitempty"`
	DryRun        bool   `json:"dryRun,omitempty"`
	// Query holds further options, such as container and previous for logs or
	// command for exec.
	Query map[string][]string `json:"query,omitempty"`
}

// WithRecorder reports every resource request of a context to fn.
func WithRecorder(ctx context.Context, fn func(Access)) context.Context {
	return context.WithValue(ctx, recorderKey, fn)
}

func unauthorized() error {
	return &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: http.StatusUnauthorized,
		Reason: metav1.StatusReasonUnauthorized, Message: "Unauthorized"}}
}

// authenticate returns the user of a request, before impersonation.
func (s *Server) authenticate(r *http.Request) (sim.User, error) {
	if u, ok := r.Context().Value(userKey).(sim.User); ok {
		return u, nil
	}
	if t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && t != "" {
		if s.Token != "" && subtle.ConstantTimeCompare([]byte(t), []byte(s.Token)) == 1 {
			return sim.Admin(), nil
		}
		u, err := s.Cluster.TokenUser(t)
		if err != nil {
			return u, unauthorized()
		}
		return u, nil
	}
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		u, err := s.Cluster.CertificateUser(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: r.TLS.PeerCertificates[0].Raw}))
		if err != nil {
			return u, unauthorized()
		}
		return u, nil
	}
	if s.Token == "" {
		return sim.Admin(), nil
	}
	return sim.User{}, unauthorized()
}

// superuser reports whether authorization can be skipped. The admin keeps
// access even if an exercise deletes the bootstrap bindings.
func superuser(u sim.User) bool {
	return slices.Contains(u.Groups, "system:masters") || slices.Contains(u.Groups, "kubeadm:cluster-admins")
}

// impersonate applies the Impersonate-* headers (kubectl --as).
func (s *Server) impersonate(r *http.Request, u sim.User) (sim.User, error) {
	name, groups, uid := r.Header.Get("Impersonate-User"), r.Header.Values("Impersonate-Group"), r.Header.Get("Impersonate-Uid")
	if name == "" {
		if len(groups) > 0 || uid != "" {
			return u, apierrors.NewInternalError(errors.New("requested impersonation of groups or uid without impersonating a user"))
		}
		return u, nil
	}
	saNS, saName := "", ""
	if rest, ok := strings.CutPrefix(name, "system:serviceaccount:"); ok {
		saNS, saName, _ = strings.Cut(rest, ":")
	}
	if !superuser(u) {
		check := func(group, resource, ns, n string) error {
			if ok, _ := s.Cluster.Allowed(u, sim.Attributes{Verb: "impersonate", Group: group, Resource: resource, Namespace: ns, Name: n}); !ok {
				return forbidden(u, sim.Attributes{Verb: "impersonate", Group: group, Resource: resource, Namespace: ns, Name: n})
			}
			return nil
		}
		err := check("", "users", "", name)
		if saName != "" {
			err = check("", "serviceaccounts", saNS, saName)
		}
		for _, g := range groups {
			if err == nil {
				err = check("", "groups", "", g)
			}
		}
		if err != nil {
			return u, err
		}
	}
	out := sim.User{Name: name, UID: uid, Groups: slices.Clone(groups)}
	if saName != "" && len(groups) == 0 {
		out.Groups = sim.ServiceAccountUser(saNS, saName).Groups
	}
	if name != "system:anonymous" && !slices.Contains(out.Groups, "system:authenticated") {
		out.Groups = append(out.Groups, "system:authenticated")
	}
	return out, nil
}

// forbidden builds the error of the API server for a denied request.
func forbidden(u sim.User, a sim.Attributes) error {
	if a.Path != "" {
		return &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden,
			Message: fmt.Sprintf("forbidden: User %q cannot %s path %q", u.Name, a.Verb, a.Path), Details: &metav1.StatusDetails{}}}
	}
	res := a.Resource
	if a.Subresource != "" {
		res += "/" + a.Subresource
	}
	where := "at the cluster scope"
	if a.Namespace != "" {
		where = fmt.Sprintf("in the namespace %q", a.Namespace)
	}
	return apierrors.NewForbidden(schema.GroupResource{Group: a.Group, Resource: a.Resource}, a.Name,
		fmt.Errorf("User %q cannot %s resource %q in API group %q %s", u.Name, a.Verb, res, a.Group, where)) //nolint:staticcheck // original text
}

func (s *Server) authorize(u sim.User, a sim.Attributes) error {
	if superuser(u) {
		return nil
	}
	if ok, _ := s.Cluster.Allowed(u, a); ok {
		return nil
	}
	return forbidden(u, a)
}
