package sim

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/itdrills/kubedrill/internal/registry"
)

var gvrCRDs = apiextensionsv1.SchemeGroupVersion.WithResource("customresourcedefinitions")

// loadCRDs rebuilds the list of served custom resources.
func (c *Cluster) loadCRDs() {
	var out []*registry.Resource
	for _, crd := range listTyped[*apiextensionsv1.CustomResourceDefinition](c, gvrCRDs, "") {
		out = append(out, registry.FromCRD(crd)...)
	}
	c.dyn.Store(&out)
}

func asCRD(o runtime.Object) *apiextensionsv1.CustomResourceDefinition {
	crd, ok := o.(*apiextensionsv1.CustomResourceDefinition)
	if !ok {
		return nil
	}
	defaultCRD(crd)
	return crd
}

func defaultCRD(crd *apiextensionsv1.CustomResourceDefinition) {
	n := &crd.Spec.Names
	if n.Singular == "" {
		n.Singular = strings.ToLower(n.Kind)
	}
	if n.ListKind == "" {
		n.ListKind = n.Kind + "List"
	}
	if crd.Spec.Conversion == nil {
		crd.Spec.Conversion = &apiextensionsv1.CustomResourceConversion{Strategy: apiextensionsv1.NoneConverter}
	}
}

func validateCRD(crd *apiextensionsv1.CustomResourceDefinition) field.ErrorList {
	var errs field.ErrorList
	spec := field.NewPath("spec")
	if want := crd.Spec.Names.Plural + "." + crd.Spec.Group; crd.Name != want {
		errs = append(errs, field.Invalid(field.NewPath("metadata", "name"), crd.Name, "must be spec.names.plural+\".\"+spec.group"))
	}
	if crd.Spec.Scope != apiextensionsv1.NamespaceScoped && crd.Spec.Scope != apiextensionsv1.ClusterScoped {
		if crd.Spec.Scope == "" {
			errs = append(errs, field.Required(spec.Child("scope"), ""))
		} else {
			errs = append(errs, field.NotSupported(spec.Child("scope"), crd.Spec.Scope, []string{"Cluster", "Namespaced"}))
		}
	}
	if crd.Spec.Names.Kind == "" {
		errs = append(errs, field.Required(spec.Child("names", "kind"), ""))
	}
	storage := 0
	for i, v := range crd.Spec.Versions {
		p := spec.Child("versions").Index(i).Child("schema", "openAPIV3Schema")
		if v.Storage {
			storage++
		}
		if v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
			errs = append(errs, field.Required(p, "schemas are required"))
		} else if v.Schema.OpenAPIV3Schema.Type == "" {
			errs = append(errs, field.Required(p.Child("type"), "must not be empty at the root"))
		} else if v.Schema.OpenAPIV3Schema.Type != "object" {
			errs = append(errs, field.Invalid(p.Child("type"), v.Schema.OpenAPIV3Schema.Type, "must be object at the root"))
		}
	}
	if storage != 1 {
		errs = append(errs, field.Invalid(spec.Child("versions"), crd.Spec.Versions, "must have exactly one version marked as storage version"))
	}
	return errs
}

// syncCRDs reports accepted names and establishes definitions.
func (c *Cluster) syncCRDs() {
	for _, crd := range listTyped[*apiextensionsv1.CustomResourceDefinition](c, gvrCRDs, "") {
		if len(crd.Status.Conditions) > 0 || crd.DeletionTimestamp != nil {
			continue
		}
		now := c.now()
		crd.Status.AcceptedNames = crd.Spec.Names
		crd.Status.Conditions = []apiextensionsv1.CustomResourceDefinitionCondition{
			{Type: apiextensionsv1.NamesAccepted, Status: apiextensionsv1.ConditionTrue, Reason: "NoConflicts", Message: "no conflicts found", LastTransitionTime: now},
			{Type: apiextensionsv1.Established, Status: apiextensionsv1.ConditionTrue, Reason: "InitialNamesAccepted", Message: "the initial names have been accepted", LastTransitionTime: now},
		}
		for _, v := range crd.Spec.Versions {
			if v.Storage {
				crd.Status.StoredVersions = []string{v.Name}
			}
		}
		_, _ = c.Store.Update(gvrCRDs, crd)
	}
}

func (c *Cluster) deleteCustomResources(crd *apiextensionsv1.CustomResourceDefinition) {
	for _, r := range registry.FromCRD(crd) {
		r = r.Stored()
		objs, _ := c.Store.List(r.GVR, "")
		for _, o := range objs {
			m, _ := meta.Accessor(o)
			_, _ = c.Store.Delete(r.GVR, m.GetNamespace(), m.GetName())
		}
	}
}

// ---------------------------------------------------------------------------
// Structural schemas: unknown fields, defaults and validation. CEL rules
// (x-kubernetes-validations) are not evaluated.

func rawValue(j apiextensionsv1.JSON) any {
	var v any
	dec := json.NewDecoder(strings.NewReader(string(j.Raw)))
	dec.UseNumber()
	if dec.Decode(&v) != nil {
		return nil
	}
	return fixNumbers(v)
}

// fixNumbers turns json.Number into int64 or float64 as unstructured data uses.
func fixNumbers(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case map[string]any:
		for k := range x {
			x[k] = fixNumbers(x[k])
		}
	case []any:
		for i := range x {
			x[i] = fixNumbers(x[i])
		}
	}
	return v
}

func schemaDefaults(v any, s *apiextensionsv1.JSONSchemaProps) {
	switch x := v.(type) {
	case map[string]any:
		for k, p := range s.Properties {
			if cur, ok := x[k]; (!ok || cur == nil && !p.Nullable) && p.Default != nil {
				x[k] = rawValue(*p.Default)
			}
			if c, ok := x[k]; ok {
				schemaDefaults(c, &p)
			}
		}
		if s.AdditionalProperties != nil && s.AdditionalProperties.Schema != nil {
			for k, c := range x {
				if _, known := s.Properties[k]; !known {
					schemaDefaults(c, s.AdditionalProperties.Schema)
				}
			}
		}
	case []any:
		if s.Items != nil && s.Items.Schema != nil {
			for _, c := range x {
				schemaDefaults(c, s.Items.Schema)
			}
		}
	}
}

// SchemaOf returns the schema of a custom resource version or nil.
func SchemaOf(r *registry.Resource) *apiextensionsv1.JSONSchemaProps {
	v := r.Version()
	if v == nil || v.Schema == nil {
		return nil
	}
	return v.Schema.OpenAPIV3Schema
}

// PruneUnknown removes fields the schema does not specify and returns their
// paths, like the API server does for custom resources.
func PruneUnknown(r *registry.Resource, obj map[string]any) []string {
	s := SchemaOf(r)
	if s == nil {
		return nil
	}
	var unknown []string
	var walk func(v any, s *apiextensionsv1.JSONSchemaProps, path string, root bool)
	walk = func(v any, s *apiextensionsv1.JSONSchemaProps, path string, root bool) {
		switch x := v.(type) {
		case map[string]any:
			preserve := s.XPreserveUnknownFields != nil && *s.XPreserveUnknownFields
			for _, k := range sortedKeys(x) {
				if (root || s.XEmbeddedResource) && (k == "apiVersion" || k == "kind" || k == "metadata") {
					continue
				}
				p := k
				if path != "" {
					p = path + "." + k
				}
				if sub, ok := s.Properties[k]; ok {
					walk(x[k], &sub, p, false)
				} else if a := s.AdditionalProperties; a != nil && (a.Allows || a.Schema != nil) {
					if a.Schema != nil {
						walk(x[k], a.Schema, p, false)
					}
				} else if !preserve {
					unknown = append(unknown, p)
					delete(x, k)
				}
			}
		case []any:
			if s.Items != nil && s.Items.Schema != nil {
				for i := range x {
					walk(x[i], s.Items.Schema, fmt.Sprintf("%s[%d]", path, i), false)
				}
			}
		}
	}
	walk(obj, s, "", true)
	return unknown
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func jsonType(v any) string {
	switch x := v.(type) {
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case bool:
		return "boolean"
	case int64, int:
		return "integer"
	case float64:
		if x == math.Trunc(x) {
			return "integer"
		}
		return "number"
	}
	return "null"
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case int64:
		return float64(x)
	case float64:
		return x
	}
	return 0
}

func validateSchema(v any, s *apiextensionsv1.JSONSchemaProps, p *field.Path) field.ErrorList {
	var errs field.ErrorList
	if v == nil && s.Nullable {
		return nil
	}
	t := jsonType(v)
	if s.XIntOrString {
		if t != "integer" && t != "string" {
			return append(errs, field.Invalid(p, t, fmt.Sprintf("%s in body must be of type integer,string: %q", p, t)))
		}
	} else if s.Type != "" && t != s.Type && (s.Type != "number" || t != "integer") {
		return append(errs, field.TypeInvalid(p, v, fmt.Sprintf("%s in body must be of type %s: %q", p, s.Type, t)))
	}
	if len(s.Enum) > 0 {
		var allowed []string
		ok := false
		for _, e := range s.Enum {
			ev := rawValue(e)
			ok = ok || fmt.Sprint(ev) == fmt.Sprint(v)
			allowed = append(allowed, fmt.Sprint(ev))
		}
		if !ok {
			errs = append(errs, field.NotSupported(p, v, allowed))
		}
	}
	switch x := v.(type) {
	case string:
		n := int64(utf8.RuneCountInString(x))
		if s.MinLength != nil && n < *s.MinLength {
			errs = append(errs, field.Invalid(p, x, fmt.Sprintf("%s in body should be at least %d chars long", p, *s.MinLength)))
		}
		if s.MaxLength != nil && n > *s.MaxLength {
			errs = append(errs, field.TooLong(p, x, int(*s.MaxLength)))
		}
		if s.Pattern != "" {
			if re, err := regexp.Compile(s.Pattern); err == nil && !re.MatchString(x) {
				errs = append(errs, field.Invalid(p, x, fmt.Sprintf("%s in body should match '%s'", p, s.Pattern)))
			}
		}
	case int64, float64:
		f := toFloat(v)
		if s.Minimum != nil && (f < *s.Minimum || s.ExclusiveMinimum && f == *s.Minimum) {
			op := "greater than or equal to"
			if s.ExclusiveMinimum {
				op = "greater than"
			}
			errs = append(errs, field.Invalid(p, v, fmt.Sprintf("%s in body should be %s %v", p, op, *s.Minimum)))
		}
		if s.Maximum != nil && (f > *s.Maximum || s.ExclusiveMaximum && f == *s.Maximum) {
			op := "less than or equal to"
			if s.ExclusiveMaximum {
				op = "less than"
			}
			errs = append(errs, field.Invalid(p, v, fmt.Sprintf("%s in body should be %s %v", p, op, *s.Maximum)))
		}
	case []any:
		if s.MinItems != nil && int64(len(x)) < *s.MinItems {
			errs = append(errs, field.Invalid(p, int64(len(x)), fmt.Sprintf("%s in body should have at least %d items", p, *s.MinItems)))
		}
		if s.MaxItems != nil && int64(len(x)) > *s.MaxItems {
			errs = append(errs, field.TooMany(p, len(x), int(*s.MaxItems)))
		}
		if s.Items != nil && s.Items.Schema != nil {
			for i := range x {
				errs = append(errs, validateSchema(x[i], s.Items.Schema, p.Index(i))...)
			}
		}
	case map[string]any:
		for _, r := range s.Required {
			if _, ok := x[r]; !ok {
				errs = append(errs, field.Required(p.Child(r), ""))
			}
		}
		for _, k := range sortedKeys(x) {
			if sub, ok := s.Properties[k]; ok {
				errs = append(errs, validateSchema(x[k], &sub, p.Child(k))...)
			} else if s.AdditionalProperties != nil && s.AdditionalProperties.Schema != nil {
				errs = append(errs, validateSchema(x[k], s.AdditionalProperties.Schema, p.Key(k))...)
			}
		}
	}
	return errs
}

func validateCustomResource(r *registry.Resource, obj runtime.Unstructured) field.ErrorList {
	s := SchemaOf(r)
	if s == nil {
		return nil
	}
	body := map[string]any{}
	for k, v := range obj.UnstructuredContent() {
		if k != "metadata" && k != "apiVersion" && k != "kind" {
			body[k] = v
		}
	}
	return validateSchema(body, s, nil)
}
