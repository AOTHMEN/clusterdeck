package mock

import (
	"os"
	"testing"
)

func TestAWSClusterClassCopy(t *testing.T) {
	src, err := os.ReadFile("../../deploy/clusterclasses/aws/clusterclass.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if string(src) != awsClusterClassYAML {
		t.Fatal("internal/mock/clusterclass-aws.yaml differs from deploy/clusterclasses/aws/clusterclass.yaml: copy it again")
	}
	cc := awsClusterClass()
	if cc == nil || cc.GetName() != "aws-quick-start" || len(cc.Object["spec"].(map[string]any)["variables"].([]any)) < 10 {
		t.Fatalf("%v", cc)
	}
}
