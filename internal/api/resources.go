package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
	"k8s.io/apimachinery/pkg/types"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/scheme"
	kjson "sigs.k8s.io/json"
	"sigs.k8s.io/yaml"

	"github.com/itdrills/kubedrill/internal/registry"
	"github.com/itdrills/kubedrill/internal/sim"
)

// request is a parsed resource request.
type request struct {
	res         *registry.Resource
	namespace   string
	name        string
	subresource string
	// stored is the resource under which the objects are kept.
	stored *registry.Resource
}

func (s *Server) parse(gv schema.GroupVersion, rest string) (*request, error) {
	segs := strings.Split(strings.Trim(rest, "/"), "/")
	lookup := func(name string) *registry.Resource {
		return s.Cluster.Lookup(gv.WithResource(name))
	}
	req := &request{}
	if segs[0] == "namespaces" && len(segs) >= 3 && lookup(segs[2]) != nil && segs[2] != "status" && segs[2] != "finalize" {
		req.namespace = segs[1]
		segs = segs[2:]
	}
	req.res = lookup(segs[0])
	if req.res == nil {
		return nil, notFoundPath()
	}
	if len(segs) > 1 {
		req.name = segs[1]
	}
	if len(segs) > 2 {
		req.subresource = segs[2]
	}
	if len(segs) > 3 {
		return nil, notFoundPath()
	}
	if req.res.Namespaced && req.namespace == "" && req.name != "" {
		return nil, notFoundPath()
	}
	if !req.res.Namespaced && req.namespace != "" {
		return nil, notFoundPath()
	}
	if req.subresource != "" {
		if !slices.Contains(req.res.Subresources, req.subresource) {
			return nil, notFoundPath()
		}
	}
	req.stored = req.res.Stored()
	return req, nil
}

// attributes describes a request for authorization and for the recorder.
func attributes(r *http.Request, req *request) sim.Attributes {
	a := sim.Attributes{Namespace: req.namespace, Group: req.res.GVR.Group, Resource: req.res.GVR.Resource, Subresource: req.subresource, Name: req.name}
	if a.Resource == "namespaces" {
		a.Namespace = a.Name
	}
	w := r.URL.Query().Get("watch")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		switch {
		case w == "true" || w == "1":
			a.Verb = "watch"
		case req.name == "":
			a.Verb = "list"
		default:
			a.Verb = "get"
		}
		if req.subresource == "exec" || req.subresource == "attach" || req.subresource == "portforward" {
			// WebSocket requests are GET requests but count as create.
			a.Verb = "create"
		}
	case http.MethodPost:
		a.Verb = "create"
	case http.MethodPut:
		a.Verb = "update"
	case http.MethodPatch:
		a.Verb = "patch"
	case http.MethodDelete:
		if a.Verb = "delete"; req.name == "" {
			a.Verb = "deletecollection"
		}
	}
	return a
}

func record(r *http.Request, a sim.Attributes) {
	fn, ok := r.Context().Value(recorderKey).(func(Access))
	if !ok {
		return
	}
	q := r.URL.Query()
	acc := Access{Verb: a.Verb, Group: a.Group, Resource: a.Resource, Subresource: a.Subresource, Namespace: a.Namespace, Name: a.Name,
		LabelSelector: q.Get("labelSelector"), FieldSelector: q.Get("fieldSelector"), DryRun: q.Has("dryRun")}
	for _, k := range []string{"container", "previous", "tailLines", "sinceSeconds", "sinceTime", "timestamps", "command", "follow"} {
		if v := q[k]; len(v) > 0 {
			if acc.Query == nil {
				acc.Query = map[string][]string{}
			}
			acc.Query[k] = v
		}
	}
	fn(acc)
}

func (s *Server) serveResource(w http.ResponseWriter, r *http.Request, gv schema.GroupVersion, rest string, user sim.User) {
	req, err := s.parse(gv, rest)
	if err != nil {
		writeStatus(w, err)
		return
	}
	a := attributes(r, req)
	if a.Resource == "pods" && a.Subresource == "" && a.Verb == "list" {
		// Field selectors on the name count as access to that object.
		a.Name = ""
	}
	if err := s.authorize(user, a); err != nil {
		writeStatus(w, err)
		return
	}
	record(r, a)
	if req.res.Virtual {
		s.serveVirtual(w, r, req, user)
		return
	}
	q := r.URL.Query()
	dryRun := len(q["dryRun"]) > 0
	switch req.subresource {
	case "log":
		s.serveLogs(w, r, req)
		return
	case "portforward":
		writeStatus(w, apierrors.NewBadRequest(errNoPortForward.Error()))
		return
	case "exec", "attach":
		s.serveStream(w, r, req)
		return
	case "eviction":
		s.serveEviction(w, r, req, dryRun)
		return
	case "token":
		s.serveToken(w, r, req)
		return
	case "scale":
		s.serveScale(w, r, req, dryRun)
		return
	}
	defer s.Cluster.TakeWarnings()
	switch r.Method {
	case http.MethodGet:
		if req.name == "" {
			if q.Get("watch") == "true" || q.Get("watch") == "1" {
				s.serveWatch(w, r, req)
				return
			}
			s.serveList(w, r, req)
			return
		}
		obj, err := s.Cluster.Store.Get(req.stored.GVR, req.namespace, req.name)
		if err != nil {
			writeStatus(w, err)
			return
		}
		if wantsTable(r) {
			writeJSON(w, http.StatusOK, s.toTable(req.res, []runtime.Object{obj}, r, true, ""))
			return
		}
		writeJSON(w, http.StatusOK, encodeObject(req.res, obj))
	case http.MethodPost:
		if req.name != "" {
			writeStatus(w, apierrors.NewMethodNotSupported(req.res.GVR.GroupResource(), "create on item"))
			return
		}
		obj, warnings, err := decodeBody(r, req.res, nil)
		if err != nil {
			writeStatus(w, err)
			return
		}
		setWarnings(w, warnings)
		m, _ := meta.Accessor(obj)
		if req.res.Namespaced {
			if m.GetNamespace() != "" && m.GetNamespace() != req.namespace {
				writeStatus(w, apierrors.NewBadRequest("the namespace of the provided object does not match the namespace sent on the request"))
				return
			}
			m.SetNamespace(req.namespace)
		}
		if csr, ok := obj.(*certificatesv1.CertificateSigningRequest); ok {
			csr.Spec.Username, csr.Spec.Groups, csr.Spec.UID, csr.Spec.Extra = user.Name, user.Groups, user.UID, nil
		}
		out, err := s.Cluster.Create(req.stored, req.store(obj), dryRun)
		setWarnings(w, s.Cluster.TakeWarnings())
		if err != nil {
			writeStatus(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, encodeObject(req.res, out))
	case http.MethodPut:
		obj, warnings, err := decodeBody(r, req.res, nil)
		if err != nil {
			writeStatus(w, err)
			return
		}
		setWarnings(w, warnings)
		m, _ := meta.Accessor(obj)
		if m.GetName() != "" && m.GetName() != req.name {
			writeStatus(w, apierrors.NewBadRequest(fmt.Sprintf("the name of the object (%s) does not match the name on the URL (%s)", m.GetName(), req.name)))
			return
		}
		m.SetName(req.name)
		m.SetNamespace(req.namespace)
		var out runtime.Object
		if req.subresource == "approval" {
			out, err = s.Cluster.Mutate(req.stored, req.namespace, req.name, "status", dryRun, func(cur runtime.Object) (runtime.Object, error) { return approve(cur, obj), nil })
		} else {
			out, err = s.Cluster.Update(req.stored, req.store(obj), req.subresource, dryRun)
		}
		setWarnings(w, s.Cluster.TakeWarnings())
		if err != nil {
			writeStatus(w, err)
			return
		}
		writeJSON(w, http.StatusOK, encodeObject(req.res, out))
	case http.MethodPatch:
		s.servePatch(w, r, req, dryRun)
	case http.MethodDelete:
		if req.name == "" {
			s.serveDeleteCollection(w, r, req, dryRun)
			return
		}
		prop := deletePropagation(r)
		out, err := s.Cluster.Delete(req.stored, req.namespace, req.name, prop, dryRun)
		if err != nil {
			writeStatus(w, err)
			return
		}
		writeJSON(w, http.StatusOK, encodeObject(req.res, out))
	default:
		writeStatus(w, apierrors.NewMethodNotSupported(req.res.GVR.GroupResource(), r.Method))
	}
}

// store converts a decoded object to the storage version.
func (r *request) store(o runtime.Object) runtime.Object {
	if r.res.ToStorage != nil {
		return r.res.ToStorage(o)
	}
	return o
}

func setWarnings(w http.ResponseWriter, warnings []string) {
	for _, msg := range warnings {
		w.Header().Add("Warning", fmt.Sprintf("299 - %q", msg))
	}
}

func deletePropagation(r *http.Request) metav1.DeletionPropagation {
	prop := metav1.DeletePropagationBackground
	if p := r.URL.Query().Get("propagationPolicy"); p != "" {
		prop = metav1.DeletionPropagation(p)
	}
	if r.Body != nil {
		var opts metav1.DeleteOptions
		if b, _ := io.ReadAll(r.Body); len(b) > 0 && json.Unmarshal(b, &opts) == nil {
			if opts.PropagationPolicy != nil {
				prop = *opts.PropagationPolicy
			} else if opts.OrphanDependents != nil && *opts.OrphanDependents {
				prop = metav1.DeletePropagationOrphan
			}
		}
	}
	return prop
}

// decodeBody decodes a request body into a typed object, honouring the
// fieldValidation query parameter (Strict is kubectl's default).
func decodeBody(r *http.Request, res *registry.Resource, data []byte) (runtime.Object, []string, error) {
	if data == nil {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, nil, apierrors.NewRequestEntityTooLargeError(err.Error())
		}
		data = b
	}
	if ct := r.Header.Get("Content-Type"); strings.Contains(ct, "yaml") {
		j, err := yaml.YAMLToJSON(data)
		if err != nil {
			return nil, nil, apierrors.NewBadRequest(err.Error())
		}
		data = j
	}
	if strings.Contains(r.Header.Get("Content-Type"), "protobuf") {
		return decodeProtobuf(res, data)
	}
	return decodeJSON(r.URL.Query().Get("fieldValidation"), res, data)
}

func decodeJSON(validation string, res *registry.Resource, data []byte) (runtime.Object, []string, error) {
	if res.CRD != nil {
		return decodeCustom(validation, res, data)
	}
	obj := res.New()
	var tm metav1.TypeMeta
	_ = json.Unmarshal(data, &tm)
	cannot := func(msg string) error {
		return apierrors.NewBadRequest(fmt.Sprintf("%s in version %q cannot be handled as a %s: %s", res.Kind, res.GVR.Version, res.Kind, msg))
	}
	if tm.Kind != "" && tm.Kind != res.Kind {
		return nil, nil, cannot(fmt.Sprintf("kind %q does not match %q", tm.Kind, res.Kind))
	}
	strictErrs, err := kjson.UnmarshalStrict(data, obj)
	if err != nil {
		return nil, nil, cannot(err.Error())
	}
	var msgs []string
	for _, e := range strictErrs {
		msgs = append(msgs, e.Error())
	}
	switch validation {
	case "Ignore":
		msgs = nil
	case "Warn", "":
		// Warnings are returned to the client.
	default: // Strict
		if len(msgs) > 0 {
			return nil, nil, cannot("strict decoding error: " + strings.Join(msgs, ", "))
		}
	}
	return obj, msgs, nil
}

// decodeCustom decodes a custom resource: unknown fields are pruned.
func decodeCustom(validation string, res *registry.Resource, data []byte) (runtime.Object, []string, error) {
	u := &unstructured.Unstructured{}
	if err := utiljson.Unmarshal(data, &u.Object); err != nil {
		return nil, nil, apierrors.NewBadRequest("error decoding patch: " + err.Error())
	}
	if u.Object == nil {
		u.Object = map[string]any{}
	}
	if k := u.GetKind(); k != "" && k != res.Kind {
		return nil, nil, apierrors.NewBadRequest(fmt.Sprintf("the kind in the data (%s) does not match the expected kind (%s)", k, res.Kind))
	}
	if v := u.GetAPIVersion(); v != "" && v != res.GVR.GroupVersion().String() {
		return nil, nil, apierrors.NewBadRequest(fmt.Sprintf("the API version in the data (%s) does not match the expected API version (%s)", v, res.GVR.GroupVersion()))
	}
	u.SetGroupVersionKind(res.GVK())
	var msgs []string
	for _, p := range sim.PruneUnknown(res, u.Object) {
		msgs = append(msgs, fmt.Sprintf("unknown field %q", p))
	}
	if validation == "Ignore" {
		msgs = nil
	} else if validation != "Warn" && validation != "" && len(msgs) > 0 {
		return nil, nil, apierrors.NewBadRequest(fmt.Sprintf("%s in version %q cannot be handled as a %s: strict decoding error: %s", res.Kind, res.GVR.Version, res.Kind, strings.Join(msgs, ", ")))
	}
	return u, msgs, nil
}

// selectors

func listOptions(r *http.Request) (labels.Selector, fields.Selector, error) {
	q := r.URL.Query()
	ls := labels.Everything()
	if v := q.Get("labelSelector"); v != "" {
		s, err := labels.Parse(v)
		if err != nil {
			return nil, nil, apierrors.NewBadRequest(err.Error())
		}
		ls = s
	}
	fs := fields.Everything()
	if v := q.Get("fieldSelector"); v != "" {
		s, err := fields.ParseSelector(v)
		if err != nil {
			return nil, nil, apierrors.NewBadRequest(err.Error())
		}
		fs = s
	}
	return ls, fs, nil
}

// fieldLabels are the field selectors the API server supports besides
// metadata.name and metadata.namespace.
var fieldLabels = map[string][]string{
	"Pod": {"spec.nodeName", "spec.restartPolicy", "spec.schedulerName", "spec.serviceAccountName", "spec.hostNetwork", "status.phase", "status.podIP", "status.podIPs", "status.nominatedNodeName"},
	"Event": {"involvedObject.kind", "involvedObject.namespace", "involvedObject.name", "involvedObject.uid", "involvedObject.apiVersion",
		"involvedObject.resourceVersion", "involvedObject.fieldPath", "reason", "reportingComponent", "source", "type"},
	"Node": {"spec.unschedulable"}, "Namespace": {"status.phase"}, "Secret": {"type"}, "ReplicaSet": {"status.replicas"}, "Job": {"status.successful"},
	"Service": {"spec.clusterIP", "spec.type"}, "CertificateSigningRequest": {"spec.signerName"},
}

func checkFields(res *registry.Resource, fs fields.Selector) error {
	allowed := fieldLabels[res.Kind]
	if v := res.Version(); v != nil {
		for _, f := range v.SelectableFields {
			allowed = append(allowed, strings.TrimPrefix(f.JSONPath, "."))
		}
	}
	for _, q := range fs.Requirements() {
		if q.Field != "metadata.name" && (q.Field != "metadata.namespace" || !res.Namespaced) && !slices.Contains(allowed, q.Field) {
			if res.CRD != nil || fieldLabels[res.Kind] != nil {
				return apierrors.NewBadRequest(fmt.Sprintf("field label not supported: %s", q.Field))
			}
			return apierrors.NewBadRequest(fmt.Sprintf("%q is not a known field selector: only \"metadata.name\", \"metadata.namespace\"", q.Field))
		}
	}
	return nil
}

// fieldAliases maps selector names to the JSON path of the value.
var fieldAliases = map[string]string{"source": "source.component", "reportingComponent": "reportingComponent", "status.successful": "status.succeeded"}

// fieldValue resolves a dotted field path ("spec.nodeName") on an object.
func fieldValue(obj runtime.Object, path string) string {
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return ""
	}
	if p, ok := fieldAliases[path]; ok {
		path = p
	}
	var cur any = u
	for _, p := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = m[p]
	}
	switch v := cur.(type) {
	case nil:
		switch path {
		case "spec.unschedulable", "spec.hostNetwork":
			return "false"
		case "status.succeeded", "status.replicas":
			return "0"
		}
		return ""
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

func matches(obj runtime.Object, ls labels.Selector, fs fields.Selector) bool {
	m, err := meta.Accessor(obj)
	if err != nil {
		return false
	}
	if !ls.Matches(labels.Set(m.GetLabels())) {
		return false
	}
	if fs.Empty() {
		return true
	}
	for _, req := range fs.Requirements() {
		v := fieldValue(obj, req.Field)
		switch req.Operator {
		case "=", "==":
			if v != req.Value {
				return false
			}
		case "!=":
			if v == req.Value {
				return false
			}
		}
	}
	return true
}

func (s *Server) serveList(w http.ResponseWriter, r *http.Request, req *request) {
	ls, fs, err := listOptions(r)
	if err == nil {
		err = checkFields(req.res, fs)
	}
	if err != nil {
		writeStatus(w, err)
		return
	}
	objs, rv := s.Cluster.Store.List(req.stored.GVR, req.namespace)
	var items []runtime.Object
	for _, o := range objs {
		if matches(o, ls, fs) {
			items = append(items, o)
		}
	}
	if wantsTable(r) {
		writeJSON(w, http.StatusOK, s.toTable(req.res, items, r, true, strconv.FormatUint(rv, 10)))
		return
	}
	list := map[string]any{
		"kind": req.res.ListKind, "apiVersion": req.res.GVR.GroupVersion().String(),
		"metadata": map[string]any{"resourceVersion": strconv.FormatUint(rv, 10)},
	}
	enc := make([]runtime.Object, 0, len(items))
	for _, o := range items {
		enc = append(enc, encodeObject(req.res, o))
	}
	list["items"] = enc
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) serveDeleteCollection(w http.ResponseWriter, r *http.Request, req *request, dryRun bool) {
	ls, fs, err := listOptions(r)
	if err != nil {
		writeStatus(w, err)
		return
	}
	prop := deletePropagation(r)
	objs, rv := s.Cluster.Store.List(req.stored.GVR, req.namespace)
	var deleted []runtime.Object
	for _, o := range objs {
		if !matches(o, ls, fs) {
			continue
		}
		m, _ := meta.Accessor(o)
		if req.res.Kind == "Namespace" {
			continue
		}
		if out, err := s.Cluster.Delete(req.stored, m.GetNamespace(), m.GetName(), prop, dryRun); err == nil {
			deleted = append(deleted, encodeObject(req.res, out))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"kind": req.res.ListKind, "apiVersion": req.res.GVR.GroupVersion().String(),
		"metadata": map[string]any{"resourceVersion": strconv.FormatUint(rv, 10)}, "items": deleted,
	})
}

// serveWatch streams watch events as newline-delimited JSON.
func (s *Server) serveWatch(w http.ResponseWriter, r *http.Request, req *request) {
	ls, fs, err := listOptions(r)
	if err != nil {
		writeStatus(w, err)
		return
	}
	q := r.URL.Query()
	rvStr := q.Get("resourceVersion")
	sendInitial := q.Get("sendInitialEvents") == "true" || rvStr == "" || rvStr == "0"
	var fromRV uint64
	if !sendInitial {
		fromRV, err = strconv.ParseUint(rvStr, 10, 64)
		if err != nil {
			writeStatus(w, apierrors.NewBadRequest("invalid resourceVersion"))
			return
		}
	}
	ch, cancel, err := s.Cluster.Store.Watch(req.stored.GVR, req.namespace, fromRV, sendInitial)
	if err != nil {
		writeStatus(w, err)
		return
	}
	defer cancel()
	timeout := 30 * time.Minute
	if ts := q.Get("timeoutSeconds"); ts != "" {
		if n, err := strconv.Atoi(ts); err == nil && n > 0 {
			timeout = time.Duration(n) * time.Second
		}
	}
	table := wantsTable(r)
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache, private")
	w.Header().Set("Transfer-Encoding", "chunked")
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}
	enc := json.NewEncoder(w)
	first := true
	send := func(t watch.EventType, obj runtime.Object) bool {
		var out any = encodeObject(req.res, obj)
		if table && t != watch.Bookmark {
			tbl := s.toTable(req.res, []runtime.Object{obj}, r, first, "")
			first = false
			out = tbl
		}
		if err := enc.Encode(map[string]any{"type": t, "object": out}); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	initialPending := sendInitial && q.Get("sendInitialEvents") == "true"
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	idle := time.NewTimer(50 * time.Millisecond)
	defer idle.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
			return
		case <-idle.C:
			if initialPending {
				initialPending = false
				bm := req.res.New()
				m, _ := meta.Accessor(bm)
				m.SetResourceVersion(strconv.FormatUint(s.Cluster.Store.ResourceVersion(), 10))
				m.SetAnnotations(map[string]string{metav1.InitialEventsAnnotationKey: "true"})
				if !send(watch.Bookmark, bm) {
					return
				}
			}
		case e, ok := <-ch:
			if !ok {
				return
			}
			if !matches(e.Object, ls, fs) && e.Type != watch.Deleted {
				continue
			}
			if e.Type == watch.Deleted && !matches(e.Object, ls, fs) {
				continue
			}
			if !send(e.Type, e.Object) {
				return
			}
			if initialPending {
				idle.Reset(50 * time.Millisecond)
			}
		}
	}
}

// servePatch applies JSON, merge, strategic merge or (simplified)
// server-side apply patches.
func (s *Server) servePatch(w http.ResponseWriter, r *http.Request, req *request, dryRun bool) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeStatus(w, apierrors.NewRequestEntityTooLargeError(err.Error()))
		return
	}
	pt := types.PatchType(strings.Split(r.Header.Get("Content-Type"), ";")[0])
	validation := r.URL.Query().Get("fieldValidation")
	var warnings []string
	if pt == types.ApplyYAMLPatchType || pt == types.ApplyCBORPatchType {
		if pt == types.ApplyCBORPatchType {
			writeStatus(w, unsupportedMediaType(string(pt), req.res.CRD != nil))
			return
		}
		jdata, err := yaml.YAMLToJSON(data)
		if err != nil {
			writeStatus(w, apierrors.NewBadRequest(err.Error()))
			return
		}
		data = jdata
		if req.res.CRD != nil {
			pt = types.MergePatchType
		} else {
			pt = types.StrategicMergePatchType
		}
		// Server-side apply (simplified): create if missing, otherwise merge.
		if _, err := s.Cluster.Store.Get(req.stored.GVR, req.namespace, req.name); apierrors.IsNotFound(err) && req.subresource == "" {
			obj, warns, err := decodeJSON(validation, req.res, data)
			if err != nil {
				writeStatus(w, err)
				return
			}
			setWarnings(w, warns)
			m, _ := meta.Accessor(obj)
			m.SetName(req.name)
			if req.res.Namespaced {
				m.SetNamespace(req.namespace)
			}
			out, err := s.Cluster.Create(req.stored, req.store(obj), dryRun)
			setWarnings(w, s.Cluster.TakeWarnings())
			if err != nil {
				writeStatus(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, encodeObject(req.res, out))
			return
		}
	}
	if req.res.CRD != nil && pt == types.StrategicMergePatchType {
		writeStatus(w, unsupportedMediaType(string(pt), true))
		return
	}
	sub := req.subresource
	if sub == "approval" {
		sub = "status"
	}
	out, err := s.Cluster.Mutate(req.stored, req.namespace, req.name, sub, dryRun, func(cur runtime.Object) (runtime.Object, error) {
		orig, err := json.Marshal(encodeObject(req.res, cur))
		if err != nil {
			return nil, err
		}
		switch pt {
		case types.JSONPatchType, types.MergePatchType, types.StrategicMergePatchType:
		default:
			return nil, unsupportedMediaType(string(pt), req.res.CRD != nil)
		}
		patched, err := applyPatch(pt, orig, data, req.res.New())
		if err != nil {
			return nil, err
		}
		obj, warns, err := decodeJSON(validation, req.res, patched)
		if err != nil {
			return nil, err
		}
		warnings = warns
		m, _ := meta.Accessor(obj)
		// Patches do not carry optimistic concurrency unless explicitly set.
		cm, _ := meta.Accessor(cur)
		if m.GetResourceVersion() == cm.GetResourceVersion() {
			m.SetResourceVersion("")
		}
		return req.store(obj), nil
	})
	warnings = append(warnings, s.Cluster.TakeWarnings()...)
	if err != nil {
		writeStatus(w, err)
		return
	}
	setWarnings(w, warnings)
	writeJSON(w, http.StatusOK, encodeObject(req.res, out))
}

// scalePaths returns where a resource keeps the values of its scale
// subresource.
func scalePaths(res *registry.Resource) (spec, status, selector []string) {
	split := func(p string) []string { return strings.Split(strings.TrimPrefix(p, "."), ".") }
	if v := res.Version(); v != nil && v.Subresources != nil && v.Subresources.Scale != nil {
		sc := v.Subresources.Scale
		spec, status = split(sc.SpecReplicasPath), split(sc.StatusReplicasPath)
		if sc.LabelSelectorPath != nil {
			selector = split(*sc.LabelSelectorPath)
		}
		return spec, status, selector
	}
	return []string{"spec", "replicas"}, []string{"status", "replicas"}, nil
}

// serveScale implements the scale subresource.
func (s *Server) serveScale(w http.ResponseWriter, r *http.Request, req *request, dryRun bool) {
	specPath, statusPath, selPath := scalePaths(req.res)
	toScale := func(obj runtime.Object) (*autoscalingv1.Scale, map[string]any) {
		sc := &autoscalingv1.Scale{TypeMeta: metav1.TypeMeta{Kind: "Scale", APIVersion: "autoscaling/v1"}}
		m, _ := meta.Accessor(obj)
		sc.ObjectMeta = metav1.ObjectMeta{Name: m.GetName(), Namespace: m.GetNamespace(), UID: m.GetUID(),
			ResourceVersion: m.GetResourceVersion(), CreationTimestamp: m.GetCreationTimestamp()}
		u, _ := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		n, _, _ := unstructured.NestedInt64(u, specPath...)
		sc.Spec.Replicas = int32(n) //nolint:gosec // replica counts are small
		n, _, _ = unstructured.NestedInt64(u, statusPath...)
		sc.Status.Replicas = int32(n) //nolint:gosec // replica counts are small
		if selPath != nil {
			sc.Status.Selector, _, _ = unstructured.NestedString(u, selPath...)
		} else if sel, ok, _ := unstructured.NestedMap(u, "spec", "selector"); ok {
			var ls metav1.LabelSelector
			if runtime.DefaultUnstructuredConverter.FromUnstructured(sel, &ls) == nil {
				if x, err := metav1.LabelSelectorAsSelector(&ls); err == nil {
					sc.Status.Selector = x.String()
				}
			}
		}
		return sc, u
	}
	if r.Method == http.MethodGet {
		obj, err := s.Cluster.Store.Get(req.stored.GVR, req.namespace, req.name)
		if err != nil {
			writeStatus(w, err)
			return
		}
		sc, _ := toScale(obj)
		writeJSON(w, http.StatusOK, sc)
		return
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeStatus(w, err)
		return
	}
	pt := types.PatchType(strings.Split(r.Header.Get("Content-Type"), ";")[0])
	out, err := s.Cluster.Mutate(req.stored, req.namespace, req.name, "", dryRun, func(cur runtime.Object) (runtime.Object, error) {
		sc, u := toScale(cur)
		orig, _ := json.Marshal(sc)
		var want autoscalingv1.Scale
		if r.Method == http.MethodPut {
			if _, _, err := protoSerializer.Decode(data, nil, &want); err != nil {
				if err := json.Unmarshal(data, &want); err != nil {
					return nil, apierrors.NewBadRequest(err.Error())
				}
			}
		} else {
			next, err := applyPatch(pt, orig, data, nil)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(next, &want); err != nil {
				return nil, apierrors.NewBadRequest(err.Error())
			}
		}
		if want.ResourceVersion != "" && want.ResourceVersion != sc.ResourceVersion {
			return nil, apierrors.NewConflict(req.res.GVR.GroupResource(), req.name, fmt.Errorf("the object has been modified; please apply your changes to the latest version and try again"))
		}
		if want.Spec.Replicas < 0 {
			return nil, apierrors.NewInvalid(schema.GroupKind{Group: "autoscaling", Kind: "Scale"}, req.name,
				field.ErrorList{field.Invalid(field.NewPath("spec", "replicas"), want.Spec.Replicas, "must be greater than or equal to 0")})
		}
		if err := unstructured.SetNestedField(u, int64(want.Spec.Replicas), specPath...); err != nil {
			return nil, err
		}
		if cu, ok := cur.(*unstructured.Unstructured); ok {
			cu.Object = u
		} else {
			cur = req.stored.New()
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u, cur); err != nil {
				return nil, err
			}
		}
		m, _ := meta.Accessor(cur)
		m.SetResourceVersion("")
		return cur, nil
	})
	if err != nil {
		writeStatus(w, err)
		return
	}
	sc, _ := toScale(out)
	writeJSON(w, http.StatusOK, sc)
}

// applyPatch applies a patch to a JSON document. schema is the Go type for
// strategic merge patches; nil treats them as merge patches.
func applyPatch(pt types.PatchType, orig, data []byte, schema runtime.Object) ([]byte, error) {
	if pt == types.JSONPatchType {
		p, err := jsonpatch.DecodePatch(data)
		if err != nil {
			return nil, apierrors.NewBadRequest(err.Error())
		}
		out, err := p.Apply(orig)
		if err != nil {
			return nil, &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: http.StatusUnprocessableEntity,
				Reason: metav1.StatusReasonInvalid, Message: "the server rejected our request due to an error in our request", Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Message: err.Error()}}}}}
		}
		return out, nil
	}
	var out []byte
	var err error
	if pt == types.StrategicMergePatchType && schema != nil {
		out, err = strategicpatch.StrategicMergePatch(orig, data, schema)
	} else {
		out, err = jsonpatch.MergePatch(orig, data)
	}
	if err != nil {
		return nil, apierrors.NewBadRequest(err.Error())
	}
	return out, nil
}

var protoSerializer = protobuf.NewSerializer(scheme.Scheme, scheme.Scheme)

// decodeProtobuf decodes Kubernetes protobuf bodies (used by typed clients
// such as `kubectl create deployment`).
func decodeProtobuf(res *registry.Resource, data []byte) (runtime.Object, []string, error) {
	into := res.New()
	obj, gvk, err := protoSerializer.Decode(data, nil, into)
	if err != nil {
		return nil, nil, apierrors.NewBadRequest("invalid protobuf body: " + err.Error())
	}
	if gvk != nil && (gvk.Kind != res.Kind || gvk.Group != res.GVR.Group) {
		return nil, nil, apierrors.NewBadRequest(fmt.Sprintf("%s in version %q cannot be handled as a %s", gvk.Kind, gvk.Version, res.Kind))
	}
	return obj, nil, nil
}
