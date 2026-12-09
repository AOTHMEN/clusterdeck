// Package health computes an Argo CD-style health state for Cluster API objects.
// Values: Healthy | Progressing | Degraded | Suspended | Missing | Unknown.
package health

import (
	"regexp"
	"strings"
	"time"

	"capi-dashboard/internal/u"
)

const (
	Healthy     = "Healthy"
	Progressing = "Progressing"
	Degraded    = "Degraded"
	Suspended   = "Suspended"
	Missing     = "Missing"
	Unknown     = "Unknown"
)

type Condition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
	Severity           string `json:"severity,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
}

// Conditions returns the "modern" (v1beta2) conditions whatever the API version:
// v1beta1 >= 1.9 exposes them in status.v1beta2.conditions, v1beta2 in status.conditions.
func Conditions(obj map[string]any) []Condition {
	list := u.Slice(obj, "status", "v1beta2", "conditions")
	if list == nil {
		list = u.Slice(obj, "status", "conditions")
	}
	if list == nil {
		list = u.Slice(obj, "status", "deprecated", "v1beta1", "conditions")
	}
	out := make([]Condition, 0, len(list))
	for _, it := range list {
		c, ok := it.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, Condition{
			Type: u.Str(c, "type"), Status: u.Str(c, "status"), Reason: u.Str(c, "reason"),
			Message: u.Str(c, "message"), Severity: u.Str(c, "severity"), LastTransitionTime: u.Str(c, "lastTransitionTime"),
		})
	}
	return out
}

var (
	progressPhases = map[string]bool{"Pending": true, "Provisioning": true, "ScalingUp": true, "ScalingDown": true, "Scaling": true, "Deleting": true, "Updating": true}
	healthyPhases  = map[string]bool{"Running": true, "Ready": true, "Provisioned": true}
	progressConds  = map[string]bool{"RollingOut": true, "ScalingUp": true, "ScalingDown": true, "Remediating": true}
	// v1beta2 conditions of negative polarity: False is the normal state ("not scaling", "not remediating"…),
	// True means an operation in progress. They never make an object Degraded.
	ignoredConds = regexp.MustCompile(`^(Paused|Deleting|RollingOut|ScalingUp|ScalingDown|Remediating|Updating|Provisioning)$`)
	// False while a change is being rolled out (machines not up to date yet): in progress, not a failure.
	rolloutConds = map[string]bool{"MachinesUpToDate": true, "UpToDate": true}
)

// ProvisionGrace: how long after its creation an object that is not ready yet counts as Progressing rather than
// Degraded, like a Deployment's progressDeadlineSeconds. While a cluster is created, Cluster API reports nothing in
// progress: its machines exist (no ScalingUp) but are not Ready until they boot and a CNI runs, so Available stays
// False for several minutes. An explicit failure (failureReason, phase Failed, severity Error) is Degraded at once.
var ProvisionGrace = 15 * time.Minute

var now = time.Now

// Of returns the health of an object.
func Of(obj map[string]any) string {
	h := of(obj)
	if h == Degraded && !failed(obj) && young(obj) {
		return Progressing
	}
	return h
}

// Provisioning tells whether a Machine is still being created: not ready yet, no failure, within ProvisionGrace of
// its creation. Its owners (MachineSet, MachineDeployment, control plane, Cluster) are then Progressing rather than
// Degraded: during a scale-up Cluster API reports ScalingUp only until the Machine objects exist, while the
// machines themselves take minutes to boot and join.
func Provisioning(machine map[string]any) bool {
	return young(machine) && !failed(machine) && of(machine) != Healthy
}

func failed(obj map[string]any) bool {
	if u.Str(obj, "status", "failureReason") != "" || u.Str(obj, "status", "failureMessage") != "" || u.Str(obj, "status", "phase") == "Failed" {
		return true
	}
	for _, c := range Conditions(obj) {
		if c.Status == "False" && c.Severity == "Error" {
			return true
		}
	}
	return false
}

func young(obj map[string]any) bool {
	t, err := time.Parse(time.RFC3339, u.Str(obj, "metadata", "creationTimestamp"))
	return err == nil && now().Sub(t) < ProvisionGrace
}

func of(obj map[string]any) string {
	if obj == nil {
		return Missing
	}
	if u.Bool(obj, "spec", "paused") {
		return Suspended
	}
	if _, ok := u.Map(obj, "metadata", "annotations")["cluster.x-k8s.io/paused"]; ok {
		return Suspended
	}
	if u.Str(obj, "metadata", "deletionTimestamp") != "" {
		return Progressing
	}
	phase := u.Str(obj, "status", "phase")
	if u.Str(obj, "status", "failureReason") != "" || u.Str(obj, "status", "failureMessage") != "" || phase == "Failed" {
		return Degraded
	}

	conds := Conditions(obj)
	var main *Condition
	for _, t := range []string{"Available", "Ready"} {
		for i := range conds {
			if conds[i].Type == t {
				main = &conds[i]
				break
			}
		}
		if main != nil {
			break
		}
	}
	specReplicas, hasReplicas := u.Int(obj, "spec", "replicas")
	if main != nil {
		switch main.Status {
		case "True":
			if u.Str(obj, "kind") == "Cluster" && phase != "" && phase != "Provisioned" {
				return Progressing
			}
			return Healthy
		case "Unknown":
			return Progressing
		}
		if main.Severity == "Error" {
			return Degraded
		}
		if main.Severity == "Info" || main.Severity == "Warning" && progressPhases[phase] {
			return Progressing
		}
		// v1beta2: in-progress operations are reported by dedicated conditions.
		for _, c := range conds {
			if c.Status == "True" && progressConds[c.Type] {
				return Progressing
			}
		}
		if progressPhases[phase] {
			return Progressing
		}
		if hasReplicas {
			if cur, _ := u.Int(obj, "status", "replicas"); cur != specReplicas {
				return Progressing
			}
		}
		return Degraded
	}
	// Other conditions (e.g. MachineSet → MachinesReady, MachineHealthCheck → RemediationAllowed)
	var real []Condition
	inProgress := false
	for _, c := range conds {
		if ignoredConds.MatchString(c.Type) {
			inProgress = inProgress || (c.Status == "True" && progressConds[c.Type])
			continue
		}
		real = append(real, c)
	}
	if len(real) > 0 {
		allTrue, rolling := true, false
		for _, c := range real {
			if c.Status == "False" {
				if !rolloutConds[c.Type] {
					return Degraded
				}
				rolling = true
			}
			allTrue = allTrue && c.Status == "True"
		}
		if rolling || inProgress {
			return Progressing
		}
		if allTrue {
			return Healthy
		}
	}
	// Infrastructure / bootstrap objects
	if ready, ok := u.BoolOK(obj, "status", "ready"); ok {
		if ready {
			return Healthy
		}
		return Progressing
	}
	if u.Bool(obj, "status", "initialization", "provisioned") || u.Bool(obj, "status", "initialization", "dataSecretCreated") {
		return Healthy
	}
	if hasReplicas {
		if readyReplicas(obj) >= specReplicas {
			return Healthy
		}
		return Progressing
	}
	if healthyPhases[phase] {
		return Healthy
	}
	if progressPhases[phase] {
		return Progressing
	}
	if strings.HasSuffix(u.Str(obj, "kind"), "Template") || obj["status"] == nil {
		return Healthy
	}
	return Unknown
}

func readyReplicas(obj map[string]any) int64 {
	if v, ok := u.Int(obj, "status", "readyReplicas"); ok {
		return v
	}
	v, _ := u.Int(obj, "status", "availableReplicas")
	return v
}

// ReadyReplicas is exported for the "x/y ready" display.
func ReadyReplicas(obj map[string]any) int64 { return readyReplicas(obj) }

// FirstProblem returns the first useful error message.
func FirstProblem(obj map[string]any) string {
	if m := u.Str(obj, "status", "failureMessage"); m != "" {
		return m
	}
	for _, c := range Conditions(obj) {
		if c.Status == "False" && c.Message != "" && !ignoredConds.MatchString(c.Type) {
			if strings.HasPrefix(c.Message, "* ") || strings.Contains(c.Message, "\n") {
				return c.Type + ":\n" + c.Message // a list: on the lines below the condition type
			}
			return c.Type + ": " + c.Message
		}
	}
	return ""
}
