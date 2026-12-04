// Package k8sproto holds the Kubernetes types that Argo Server API messages
// embed, as protobuf messages.
//
// Kubernetes API types are not google.golang.org/protobuf messages: k8s.io/*
// v0.35 hides their ProtoMessage() marker behind a build tag and v0.36 drops
// it, and a few carry protobuf struct tags that don't match their Go types. Each type here has the same
// fields as the Kubernetes type, adds what the protobuf runtime needs, and
// encodes through the Kubernetes type's own Marshal and Unmarshal, so the wire
// format and the JSON format are unchanged.
//
// Convert with <Type>From and K8s, which cost nothing and keep nil as nil:
//
//	req := &workflowpkg.WorkflowGetRequest{GetOptions: k8sproto.GetOptionsFrom(&metav1.GetOptions{})}
//	opts := req.GetGetOptions().K8s() // *metav1.GetOptions, nil if unset
//	opts = req.GetGetOptions().K8sOrZero() // never nil
package k8sproto

//go:generate go run ../../../hack/k8sprotogen
