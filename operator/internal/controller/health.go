package controller

import (
	"sort"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	esv1 "github.com/external-services/operator/api/v1alpha1"
)

// checkResult is the outcome of one finished health-check Job.
type checkResult struct {
	JobName  string
	Created  time.Time
	Finished time.Time
	Success  bool
}

// jobResult reports whether a Job has finished and how.
func jobResult(j *batchv1.Job) (checkResult, bool) {
	r := checkResult{JobName: j.Name, Created: j.CreationTimestamp.Time}
	for _, c := range j.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete:
			r.Success, r.Finished = true, c.LastTransitionTime.Time
			return r, true
		case batchv1.JobFailed:
			r.Success, r.Finished = false, c.LastTransitionTime.Time
			return r, true
		}
	}
	return r, false
}

// healthState is what the operator remembers about a backend between
// reconciles. It lives in the backend's status, so health does not depend on
// how many finished Jobs the CronJob keeps.
type healthState struct {
	Health    esv1.BackendHealth
	Successes int32
	Failures  int32
	// The last check already counted; only later results are applied.
	LastFinished time.Time
	LastJob      string
	// Results counted by the latest evaluateHealth call (not persisted).
	NewSuccesses, NewFailures int
}

// after reports whether check r finished after the last counted check.
// Ties on the (second-precision) finish time are broken by Job name.
func (s healthState) after(r checkResult) bool {
	rt, lt := r.Finished.Truncate(time.Second), s.LastFinished.Truncate(time.Second)
	if !rt.Equal(lt) {
		return rt.After(lt)
	}
	return r.JobName > s.LastJob
}

// evaluateHealth counts every check result not counted before, in the order
// the checks finished, and applies the thresholds. It returns the new state
// and the newest result it counted (nil when there was nothing new).
//
// FailureThreshold failures in a row make a backend Unhealthy and
// SuccessThreshold successes in a row make it Healthy; a shorter run keeps
// the current state, so one blip neither drops a healthy backend nor
// restores a broken one. Because each result is counted once and the running
// totals are kept in status, Jobs may be pruned as soon as they are counted.
//
// A backend with no results yet is Unknown and receives no traffic until
// SuccessThreshold checks in a row have passed. A backend that was serving
// without checks (Unchecked) counts as Healthy when checks are turned on, so
// enabling health checks does not interrupt traffic.
func evaluateHealth(prev healthState, results []checkResult, failureThreshold, successThreshold int32) (healthState, *checkResult) {
	st := prev
	st.NewSuccesses, st.NewFailures = 0, 0
	switch st.Health {
	case esv1.HealthHealthy, esv1.HealthUnhealthy:
	case esv1.HealthUnchecked:
		st.Health = esv1.HealthHealthy
	default:
		st.Health = esv1.HealthUnknown
	}

	sorted := append([]checkResult(nil), results...)
	for i := range sorted {
		if sorted[i].Finished.IsZero() {
			sorted[i].Finished = sorted[i].Created
		}
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		a, b := sorted[i].Finished.Truncate(time.Second), sorted[j].Finished.Truncate(time.Second)
		if !a.Equal(b) {
			return a.Before(b)
		}
		return sorted[i].JobName < sorted[j].JobName
	})

	var latest *checkResult
	for i := range sorted {
		r := sorted[i]
		if !st.after(r) {
			continue
		}
		if r.Success {
			st.NewSuccesses++
			st.Successes++
			st.Failures = 0
			if st.Successes >= successThreshold {
				st.Health = esv1.HealthHealthy
			}
		} else {
			st.NewFailures++
			st.Failures++
			st.Successes = 0
			if st.Failures >= failureThreshold {
				st.Health = esv1.HealthUnhealthy
			}
		}
		st.LastFinished, st.LastJob = r.Finished, r.JobName
		latest = &sorted[i]
	}
	return st, latest
}

// isReady reports whether a backend in this state should receive traffic.
// Unknown backends (not yet checked) do not.
func isReady(h esv1.BackendHealth) bool {
	switch h {
	case esv1.HealthHealthy, esv1.HealthUnchecked:
		return true
	default:
		return false
	}
}
