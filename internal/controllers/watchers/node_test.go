package watchers

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestNodeResourcesChanged(t *testing.T) {
	node := func(resources map[string]string) *v1.Node {
		n := &v1.Node{}
		n.Status.Allocatable = v1.ResourceList{}
		for name, quantity := range resources {
			n.Status.Allocatable[v1.ResourceName(name)] = resource.MustParse(quantity)
		}
		return n
	}
	for _, tt := range []struct {
		name     string
		old, new map[string]string
		want     bool
	}{
		{name: "AMD resource appears", old: map[string]string{}, new: map[string]string{"amd.com/gpu": "1"}, want: true},
		{name: "AMD resource count changes", old: map[string]string{"amd.com/gpu": "1"}, new: map[string]string{"amd.com/gpu": "2"}, want: true},
		{name: "other resource changes", old: map[string]string{"amd.com/gpu": "1", "cpu": "4"}, new: map[string]string{"amd.com/gpu": "1", "cpu": "8"}},
		{name: "same quantity in another form", old: map[string]string{"amd.com/gpu": "1"}, new: map[string]string{"amd.com/gpu": "1000m"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := nodeResourcesChanged(node(tt.old), node(tt.new)); got != tt.want {
				t.Fatalf("changed %v, want %v", got, tt.want)
			}
		})
	}
}
