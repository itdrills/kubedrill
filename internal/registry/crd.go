package registry

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// FromCRD returns the resources served for a CustomResourceDefinition, one
// per served version. Objects are kept as unstructured data.
func FromCRD(crd *apiextensionsv1.CustomResourceDefinition) []*Resource {
	var out []*Resource
	var storage *Resource
	for _, v := range crd.Spec.Versions {
		if !v.Served && !v.Storage {
			continue
		}
		gvk := schema.GroupVersionKind{Group: crd.Spec.Group, Version: v.Name, Kind: crd.Spec.Names.Kind}
		r := &Resource{GVR: gvk.GroupVersion().WithResource(crd.Spec.Names.Plural), Kind: crd.Spec.Names.Kind, ListKind: crd.Spec.Names.ListKind,
			Singular: crd.Spec.Names.Singular, Namespaced: crd.Spec.Scope == apiextensionsv1.NamespaceScoped,
			ShortNames: crd.Spec.Names.ShortNames, Categories: crd.Spec.Names.Categories, CRD: crd}
		if v.Subresources != nil && v.Subresources.Status != nil {
			r.Subresources = append(r.Subresources, "status")
		}
		if v.Subresources != nil && v.Subresources.Scale != nil {
			r.Subresources = append(r.Subresources, "scale")
		}
		r.New = func() runtime.Object {
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(gvk)
			return u
		}
		r.NewList = func() runtime.Object { return &unstructured.UnstructuredList{} }
		if v.Storage {
			storage = r
		}
		if v.Served {
			out = append(out, r)
		}
	}
	for _, r := range out {
		if storage == nil || r == storage {
			continue
		}
		from, to := r.GVR.GroupVersion(), storage.GVR.GroupVersion()
		r.Storage = storage
		r.ToStorage = withVersion(to)
		r.FromStorage = withVersion(from)
	}
	return out
}

// withVersion is the "None" conversion strategy: only apiVersion changes.
func withVersion(gv schema.GroupVersion) func(runtime.Object) runtime.Object {
	return func(o runtime.Object) runtime.Object {
		u := o.DeepCopyObject().(*unstructured.Unstructured)
		u.SetAPIVersion(gv.String())
		return u
	}
}

// Version returns the CRD version a custom resource entry belongs to.
func (r *Resource) Version() *apiextensionsv1.CustomResourceDefinitionVersion {
	if r.CRD == nil {
		return nil
	}
	for i := range r.CRD.Spec.Versions {
		if r.CRD.Spec.Versions[i].Name == r.GVR.Version {
			return &r.CRD.Spec.Versions[i]
		}
	}
	return nil
}
