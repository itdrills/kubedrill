package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"

	"github.com/itdrills/kubedrill/internal/sim"
)

func userInfo(u sim.User) authenticationv1.UserInfo {
	ui := authenticationv1.UserInfo{Username: u.Name, UID: u.UID, Groups: u.Groups}
	for k, v := range u.Extra {
		if ui.Extra == nil {
			ui.Extra = map[string]authenticationv1.ExtraValue{}
		}
		ui.Extra[k] = v
	}
	return ui
}

// serveVirtual answers resources that are computed and never stored: access
// reviews and metrics.
func (s *Server) serveVirtual(w http.ResponseWriter, r *http.Request, req *request, u sim.User) {
	if req.res.GVR.Group == metricsv1beta1.GroupName {
		s.serveMetrics(w, r, req)
		return
	}
	obj, _, err := decodeBody(r, req.res, nil)
	if err != nil {
		writeStatus(w, err)
		return
	}
	review := func(u sim.User, ra *authorizationv1.ResourceAttributes, nra *authorizationv1.NonResourceAttributes) authorizationv1.SubjectAccessReviewStatus {
		var a sim.Attributes
		switch {
		case ra != nil:
			a = sim.Attributes{Verb: ra.Verb, Namespace: ra.Namespace, Group: ra.Group, Resource: ra.Resource, Subresource: ra.Subresource, Name: ra.Name}
		case nra != nil:
			a = sim.Attributes{Verb: nra.Verb, Path: nra.Path}
		}
		ok, why := s.Cluster.Allowed(u, a)
		return authorizationv1.SubjectAccessReviewStatus{Allowed: ok, Reason: why}
	}
	subject := func(sp authorizationv1.SubjectAccessReviewSpec) sim.User {
		return sim.User{Name: sp.User, UID: sp.UID, Groups: sp.Groups}
	}
	switch o := obj.(type) {
	case *authorizationv1.SelfSubjectAccessReview:
		o.Status = review(u, o.Spec.ResourceAttributes, o.Spec.NonResourceAttributes)
	case *authorizationv1.SubjectAccessReview:
		o.Status = review(subject(o.Spec), o.Spec.ResourceAttributes, o.Spec.NonResourceAttributes)
	case *authorizationv1.LocalSubjectAccessReview:
		o.Status = review(subject(o.Spec), o.Spec.ResourceAttributes, nil)
	case *authorizationv1.SelfSubjectRulesReview:
		if o.Spec.Namespace == "" {
			writeStatus(w, apierrors.NewBadRequest("no namespace on request"))
			return
		}
		o.Status.ResourceRules, o.Status.NonResourceRules = []authorizationv1.ResourceRule{}, []authorizationv1.NonResourceRule{}
		for _, rule := range s.Cluster.Rules(u, o.Spec.Namespace) {
			if len(rule.Resources) > 0 {
				o.Status.ResourceRules = append(o.Status.ResourceRules, authorizationv1.ResourceRule{Verbs: rule.Verbs, APIGroups: rule.APIGroups, Resources: rule.Resources, ResourceNames: rule.ResourceNames})
			}
			if len(rule.NonResourceURLs) > 0 {
				o.Status.NonResourceRules = append(o.Status.NonResourceRules, authorizationv1.NonResourceRule{Verbs: rule.Verbs, NonResourceURLs: rule.NonResourceURLs})
			}
		}
	case *authenticationv1.SelfSubjectReview:
		o.Status.UserInfo = userInfo(u)
	case *authenticationv1.TokenReview:
		if tu, err := s.Cluster.TokenUser(o.Spec.Token); err == nil {
			o.Status = authenticationv1.TokenReviewStatus{Authenticated: true, User: userInfo(tu), Audiences: []string{"https://kubernetes.default.svc.cluster.local"}}
		} else {
			o.Status = authenticationv1.TokenReviewStatus{Error: "[invalid bearer token, " + err.Error() + "]"}
		}
	}
	writeJSON(w, http.StatusCreated, encodeObject(req.res, obj))
}

func usageList(cpu, mem int64) corev1.ResourceList {
	return corev1.ResourceList{corev1.ResourceCPU: *resource.NewMilliQuantity(cpu, resource.DecimalSI), corev1.ResourceMemory: *resource.NewQuantity(mem>>10<<10, resource.BinarySI)}
}

// serveMetrics implements metrics.k8s.io like metrics-server.
func (s *Server) serveMetrics(w http.ResponseWriter, r *http.Request, req *request) {
	ls, fs, err := listOptions(r)
	if err != nil {
		writeStatus(w, err)
		return
	}
	now := metav1.NewTime(s.Cluster.Now())
	window := metav1.Duration{Duration: 15 * time.Second}
	source := s.Cluster.Lookup(schema.GroupVersionResource{Version: "v1", Resource: req.res.GVR.Resource})
	metrics := func(o runtime.Object) runtime.Object {
		m, _ := meta.Accessor(o)
		om := metav1.ObjectMeta{Name: m.GetName(), Namespace: m.GetNamespace(), Labels: m.GetLabels(), CreationTimestamp: now}
		if req.res.Kind == "NodeMetrics" {
			cpu, mem := s.Cluster.NodeUsage(m.GetName())
			return &metricsv1beta1.NodeMetrics{ObjectMeta: om, Timestamp: now, Window: window, Usage: usageList(cpu, mem)}
		}
		usage := s.Cluster.PodUsage(m.GetNamespace(), m.GetName())
		if len(usage) == 0 {
			return nil
		}
		pm := &metricsv1beta1.PodMetrics{ObjectMeta: om, Timestamp: now, Window: window}
		for _, x := range usage {
			pm.Containers = append(pm.Containers, metricsv1beta1.ContainerMetrics{Name: x.Container, Usage: usageList(x.MilliCPU, x.Memory)})
		}
		return pm
	}
	if req.name != "" {
		o, err := s.Cluster.Store.Get(source.GVR, req.namespace, req.name)
		if err != nil {
			writeStatus(w, err)
			return
		}
		m := metrics(o)
		if m == nil {
			writeStatus(w, apierrors.NewNotFound(schema.GroupResource{Group: metricsv1beta1.GroupName, Resource: "podmetrics"}, req.namespace+"/"+req.name))
			return
		}
		writeJSON(w, http.StatusOK, encodeObject(req.res, m))
		return
	}
	objs, _ := s.Cluster.Store.List(source.GVR, req.namespace)
	items := []runtime.Object{}
	for _, o := range objs {
		if !matches(o, ls, fs) {
			continue
		}
		if m := metrics(o); m != nil {
			items = append(items, encodeObject(req.res, m))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"kind": req.res.ListKind, "apiVersion": metricsv1beta1.SchemeGroupVersion.String(), "metadata": map[string]any{}, "items": items})
}

func readInto(r *http.Request, v runtime.Object) error {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return apierrors.NewRequestEntityTooLargeError(err.Error())
	}
	if _, _, err := protoSerializer.Decode(b, nil, v); err == nil {
		return nil
	}
	if err := json.Unmarshal(b, v); err != nil {
		return apierrors.NewBadRequest(err.Error())
	}
	return nil
}

// serveEviction implements pods/eviction (kubectl drain).
func (s *Server) serveEviction(w http.ResponseWriter, r *http.Request, req *request, dryRun bool) {
	var ev policyv1.Eviction
	err := readInto(r, &ev)
	if err == nil && ev.DeleteOptions != nil && len(ev.DeleteOptions.DryRun) > 0 {
		dryRun = true
	}
	if err == nil {
		err = s.Cluster.Evict(req.namespace, req.name, dryRun)
	}
	if err != nil {
		writeStatus(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusSuccess, Code: http.StatusCreated})
}

// serveToken implements serviceaccounts/token (kubectl create token).
func (s *Server) serveToken(w http.ResponseWriter, r *http.Request, req *request) {
	var tr authenticationv1.TokenRequest
	err := readInto(r, &tr)
	seconds := int64(3600)
	if tr.Spec.ExpirationSeconds != nil {
		seconds = *tr.Spec.ExpirationSeconds
	}
	if err == nil && seconds < 600 {
		err = apierrors.NewInvalid(schema.GroupKind{Group: "authentication.k8s.io", Kind: "TokenRequest"}, "",
			field.ErrorList{field.Invalid(field.NewPath("spec").Child("expirationSeconds"), seconds, "may not specify a duration less than 10 minutes")})
	}
	if err == nil {
		tr.Status.Token, tr.Status.ExpirationTimestamp, err = s.Cluster.IssueToken(req.namespace, req.name, tr.Spec.Audiences, seconds)
	}
	if err != nil {
		writeStatus(w, err)
		return
	}
	tr.TypeMeta = metav1.TypeMeta{Kind: "TokenRequest", APIVersion: "authentication.k8s.io/v1"}
	tr.Name, tr.Namespace, tr.CreationTimestamp = req.name, req.namespace, metav1.NewTime(s.Cluster.Now())
	tr.Spec.ExpirationSeconds = &seconds
	writeJSON(w, http.StatusCreated, tr)
}

// approve merges the conditions of a CSR approval; nothing else may change.
func approve(cur, next runtime.Object) runtime.Object {
	have, want := cur.(*certificatesv1.CertificateSigningRequest), next.(*certificatesv1.CertificateSigningRequest)
	now := metav1.Now()
	out := have.DeepCopy()
	out.Status.Conditions = want.Status.Conditions
	for i := range out.Status.Conditions {
		if c := &out.Status.Conditions[i]; c.LastTransitionTime.IsZero() {
			c.LastTransitionTime = now
		}
	}
	return out
}

// recorder collects a response in memory.
type recorder struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) WriteHeader(code int)        { r.code = code }
func (r *recorder) Write(b []byte) (int, error) { return r.body.Write(b) }

// call answers a request that a simulated pod sends to the API server.
func (s *Server) call(method, uri, token, body string) (int, []byte) {
	req, err := http.NewRequestWithContext(context.Background(), method, "http://kubernetes.default.svc"+uri, http.NoBody)
	if err != nil {
		return http.StatusBadRequest, []byte(err.Error())
	}
	if body != "" {
		req.Body = io.NopCloser(strings.NewReader(body))
	}
	req.Header.Set("Content-Type", "application/json")
	u := sim.User{Name: "system:anonymous", Groups: []string{"system:unauthenticated"}}
	if token != "" {
		if u, err = s.Cluster.TokenUser(token); err != nil {
			b, _ := json.MarshalIndent(unauthorized().(apierrors.APIStatus).Status(), "", "  ")
			return http.StatusUnauthorized, b
		}
	}
	if req.URL.Query().Get("watch") != "" {
		return http.StatusBadRequest, []byte("watches from pods are not available in the simulator\n")
	}
	rec := &recorder{header: http.Header{}, code: http.StatusOK}
	s.ServeHTTP(rec, req.WithContext(WithUser(req.Context(), u)))
	// The API server pretty-prints for curl.
	var v any
	if json.Unmarshal(rec.body.Bytes(), &v) == nil {
		if b, err := json.MarshalIndent(v, "", "  "); err == nil {
			return rec.code, b
		}
	}
	return rec.code, rec.body.Bytes()
}
