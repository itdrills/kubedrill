package registry

import (
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// hpaV1 serves autoscaling/v1 on top of the stored autoscaling/v2 objects.
func hpaV1() *Resource {
	r := def[autoscalingv1.HorizontalPodAutoscaler, autoscalingv1.HorizontalPodAutoscalerList](autoscalingv1.SchemeGroupVersion,
		"horizontalpodautoscalers", "HorizontalPodAutoscaler", namespaced, []string{"hpa"}, "status").inAll()
	r.Storage = &Resource{GVR: autoscalingv2.SchemeGroupVersion.WithResource("horizontalpodautoscalers")} // resolved in init
	r.ToStorage = func(o runtime.Object) runtime.Object {
		in := o.(*autoscalingv1.HorizontalPodAutoscaler)
		out := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: in.ObjectMeta}
		out.Spec.ScaleTargetRef = autoscalingv2.CrossVersionObjectReference(in.Spec.ScaleTargetRef)
		out.Spec.MinReplicas, out.Spec.MaxReplicas = in.Spec.MinReplicas, in.Spec.MaxReplicas
		if t := in.Spec.TargetCPUUtilizationPercentage; t != nil {
			out.Spec.Metrics = []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
				Name: corev1.ResourceCPU, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: t}}}}
		}
		return out
	}
	r.FromStorage = func(o runtime.Object) runtime.Object {
		in := o.(*autoscalingv2.HorizontalPodAutoscaler)
		out := &autoscalingv1.HorizontalPodAutoscaler{ObjectMeta: in.ObjectMeta}
		out.Spec.ScaleTargetRef = autoscalingv1.CrossVersionObjectReference(in.Spec.ScaleTargetRef)
		out.Spec.MinReplicas, out.Spec.MaxReplicas = in.Spec.MinReplicas, in.Spec.MaxReplicas
		for _, m := range in.Spec.Metrics {
			if m.Resource != nil && m.Resource.Name == corev1.ResourceCPU {
				out.Spec.TargetCPUUtilizationPercentage = m.Resource.Target.AverageUtilization
			}
		}
		out.Status.CurrentReplicas, out.Status.DesiredReplicas = in.Status.CurrentReplicas, in.Status.DesiredReplicas
		out.Status.LastScaleTime, out.Status.ObservedGeneration = in.Status.LastScaleTime, in.Status.ObservedGeneration
		for _, m := range in.Status.CurrentMetrics {
			if m.Resource != nil && m.Resource.Name == corev1.ResourceCPU {
				out.Status.CurrentCPUUtilizationPercentage = m.Resource.Current.AverageUtilization
			}
		}
		return out
	}
	return r
}
