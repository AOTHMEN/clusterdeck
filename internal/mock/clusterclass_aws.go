package mock

import (
	_ "embed"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// clusterclass-aws.yaml: a copy of deploy/clusterclasses/aws/clusterclass.yaml (TestAWSClusterClassCopy keeps it so).
//
//go:embed clusterclass-aws.yaml
var awsClusterClassYAML string

// awsClusterClass: the ClusterClass object of the file (its templates are not needed in demo mode).
func awsClusterClass() *unstructured.Unstructured {
	for _, doc := range strings.Split(awsClusterClassYAML, "\n---") {
		var o map[string]any
		if yaml.Unmarshal([]byte(doc), &o) == nil && o["kind"] == "ClusterClass" {
			return &unstructured.Unstructured{Object: o}
		}
	}
	return nil
}
