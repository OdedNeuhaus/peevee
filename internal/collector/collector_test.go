package collector

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sversion "k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"

	"github.com/OdedNeuhaus/peevee/internal/cluster"
	"github.com/OdedNeuhaus/peevee/internal/config"
	"github.com/OdedNeuhaus/peevee/internal/model"
)

// settledMounts builds mounts old enough for their silence to mean something.
func settledMounts(keys ...string) map[string]mountInfo {
	out := map[string]mountInfo{}
	for _, k := range keys {
		out[k] = mountInfo{pods: []string{"p"}, node: "node-1", since: time.Now().Add(-time.Hour)}
	}
	return out
}

func boundPVC(ns, name string) *corev1.PersistentVolumeClaim {
	fs := corev1.PersistentVolumeFilesystem
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "pv-" + name,
			VolumeMode: &fs,
		},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
}

// A claim on a node peevee could not scrape is not an orphan. Reporting it as
// "unmounted" is the bug behind issue #4: it sends whoever reads it looking for
// a claim nobody mounts, when the real cause is on the node.
func TestUnscrapableNodeIsErrorNotUnmounted(t *testing.T) {
	c := &Collector{}
	cl := &cluster.Cluster{Name: "prod"}
	mounts := map[string]mountInfo{
		"team/data": {pods: []string{"api-0"}, node: "node-1"},
	}
	scrape := scrapeResult{
		samples:  map[string]volumeSample{},
		answered: map[string]bool{},
		failed:   map[string]string{"node-1": "not authorised to read nodes/proxy on this cluster"},
	}

	v := c.buildVolume(cl, boundPVC("team", "data"), nil, mounts, scrape, 0)

	if v.Status != model.StatusError {
		t.Fatalf("status = %q, want %q", v.Status, model.StatusError)
	}
	if !strings.Contains(v.Message, "node-1") {
		t.Errorf("message does not name the node: %q", v.Message)
	}
	if !strings.Contains(v.Message, "nodes/proxy") {
		t.Errorf("message does not carry the reason: %q", v.Message)
	}
	if v.HasStats {
		t.Error("a claim with no sample must not claim to have stats")
	}
}

// A claim with a pod on it, whose node answered and had nothing to say about
// this volume, is in use. Reporting it as "unmounted" is issue #4: it describes
// the claim when the fact belongs to the driver.
func TestMountedButUnreportedIsNotUnmounted(t *testing.T) {
	c := &Collector{}
	cl := &cluster.Cluster{Name: "prod"}
	mounts := map[string]mountInfo{
		"team/data": {pods: []string{"api-0"}, node: "node-1"},
	}
	scrape := scrapeResult{
		samples:  map[string]volumeSample{},
		answered: map[string]bool{"node-1": true},
		failed:   map[string]string{},
	}

	v := c.buildVolume(cl, boundPVC("team", "data"), nil, mounts, scrape, 0)

	if v.Status != model.StatusUnreported {
		t.Fatalf("status = %q, want %q", v.Status, model.StatusUnreported)
	}
	if v.HasStats {
		t.Error("an unreported claim must not claim to have stats")
	}
	if !strings.Contains(v.Message, "driver") {
		t.Errorf("message should point at the storage driver, got %q", v.Message)
	}
}

// Every claim from one driver being silent, while another driver in the same
// cluster reports normally, is the driver — not the claims.
func TestSilentDriverIsNamedWhenNoneOfItsClaimsReport(t *testing.T) {
	vols := []model.Volume{
		{Namespace: "a", Name: "one", Provisioner: "csi-vxflexos.dellemc.com", Status: model.StatusUnreported, Message: "generic"},
		{Namespace: "a", Name: "two", Provisioner: "csi-vxflexos.dellemc.com", Status: model.StatusUnreported, Message: "generic"},
		{Namespace: "a", Name: "three", Provisioner: "rancher.io/local-path", Status: model.StatusOK, HasStats: true},
	}

	annotateSilentDrivers(vols, settledMounts("a/one", "a/two"), time.Now())

	for _, v := range vols[:2] {
		if !strings.Contains(v.Message, "csi-vxflexos.dellemc.com") {
			t.Errorf("message does not name the driver: %q", v.Message)
		}
		if !strings.Contains(v.Message, "GET_VOLUME_STATS") {
			t.Errorf("message does not name the capability: %q", v.Message)
		}
		if !strings.Contains(v.Message, "none of 2") {
			t.Errorf("message does not carry the evidence: %q", v.Message)
		}
	}
	if vols[2].Message != "" {
		t.Errorf("a reporting claim was annotated: %q", vols[2].Message)
	}
}

// One silent claim among many that report is a claim-level problem, so blaming
// the driver there would be a confident wrong answer.
func TestDriverThatReportsElsewhereIsNotBlamed(t *testing.T) {
	vols := []model.Volume{
		{Namespace: "a", Name: "one", Provisioner: "csi.trident.netapp.io", Status: model.StatusUnreported, Message: "generic"},
		{Namespace: "a", Name: "two", Provisioner: "csi.trident.netapp.io", Status: model.StatusOK, HasStats: true},
	}

	annotateSilentDrivers(vols, settledMounts("a/one"), time.Now())

	if vols[0].Message != "generic" {
		t.Errorf("message was replaced with a driver claim: %q", vols[0].Message)
	}
}

// A claim nobody mounts has no node, so a failure elsewhere in the cluster must
// not be pinned on it.
func TestUnmountedClaimIsUnaffectedByNodeFailures(t *testing.T) {
	c := &Collector{}
	cl := &cluster.Cluster{Name: "prod"}
	scrape := scrapeResult{
		samples:  map[string]volumeSample{},
		answered: map[string]bool{},
		failed:   map[string]string{"node-1": "node is not Ready"},
	}

	v := c.buildVolume(cl, boundPVC("team", "idle"), nil, map[string]mountInfo{}, scrape, 0)

	if v.Status != model.StatusUnmounted {
		t.Fatalf("status = %q, want %q", v.Status, model.StatusUnmounted)
	}
	if !strings.Contains(v.Message, "no running pod") {
		t.Errorf("message = %q", v.Message)
	}
}

// A denied nodes/proxy call is the most common cause and looks nothing like a
// storage problem, so it must not surface as a raw client-go error.
func TestForbiddenScrapeNamesTheRBACProblem(t *testing.T) {
	err := apierrors.NewForbidden(
		schema.GroupResource{Resource: "nodes"}, "node-1", nil)

	got := scrapeError(err)

	if !strings.Contains(got, "nodes/proxy") {
		t.Errorf("scrapeError(forbidden) = %q, want it to name nodes/proxy", got)
	}
}

// Multi-line client-go errors wrap badly in a single table cell.
func TestScrapeErrorKeepsOneLine(t *testing.T) {
	got := scrapeError(&multiLineError{})
	if strings.Contains(got, "\n") {
		t.Errorf("scrapeError kept a newline: %q", got)
	}
	if got != "dial tcp: lookup node-1" {
		t.Errorf("scrapeError = %q, want the first line", got)
	}
}

type multiLineError struct{}

func (*multiLineError) Error() string { return "dial tcp: lookup node-1\n\tcaused by: no such host" }

// Finding 1. A node that was never asked — the collection deadline passed while
// it sat in the queue, or it left the cluster while its pods were still listed
// — is recorded nowhere. It must not borrow "unreported", which promises the
// node answered, or a timeout gets reported as a broken storage driver.
func TestNodeNeverScrapedIsErrorNotUnreported(t *testing.T) {
	c := &Collector{}
	cl := &cluster.Cluster{Name: "prod"}
	mounts := map[string]mountInfo{
		"team/data": {pods: []string{"api-0"}, node: "node-7"},
	}
	scrape := scrapeResult{
		samples:  map[string]volumeSample{},
		answered: map[string]bool{"node-1": true},
		failed:   map[string]string{},
	}

	v := c.buildVolume(cl, boundPVC("team", "data"), nil, mounts, scrape, 0)

	if v.Status != model.StatusError {
		t.Fatalf("status = %q, want %q", v.Status, model.StatusError)
	}
	if !strings.Contains(v.Message, "node-7") {
		t.Errorf("message does not name the node: %q", v.Message)
	}
	if strings.Contains(v.Message, "was scraped") {
		t.Errorf("message claims the node answered when it never did: %q", v.Message)
	}
}

// Finding 5. A claim whose only consumer is a finished Job pod is orphaned, and
// orphaned claims are the ones costing money. Counting the completed pod as a
// mount hid them behind a status that reads as "in use".
func TestFinishedJobPodDoesNotHoldTheClaim(t *testing.T) {
	pods := []corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "backup-1"},
			Spec: corev1.PodSpec{
				NodeName: "node-1",
				Volumes: []corev1.Volume{{
					Name: "data",
					VolumeSource: corev1.VolumeSource{
						PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "archive"},
					},
				}},
			},
			Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
		},
	}

	if got := indexMounts(pods); len(got) != 0 {
		t.Errorf("a Succeeded pod was counted as a mount: %+v", got)
	}

	pods[0].Status.Phase = corev1.PodRunning
	if got := indexMounts(pods); len(got) != 1 {
		t.Errorf("a Running pod should hold the claim, got %+v", got)
	}
}

// Finding 6. Kubelet publishes volume statistics once a minute, so a mount made
// seconds ago has no sample yet however healthy the driver is. Convicting on
// that is a confident wrong answer from a single data point.
func TestFreshMountDoesNotConvictADriver(t *testing.T) {
	vols := []model.Volume{
		{Namespace: "a", Name: "just-mounted", Provisioner: "csi-vxflexos.dellemc.com",
			Status: model.StatusUnreported, Message: "generic"},
	}
	mounts := map[string]mountInfo{
		"a/just-mounted": {pods: []string{"p"}, node: "n1", since: time.Now().Add(-10 * time.Second)},
	}

	annotateSilentDrivers(vols, mounts, time.Now())

	if vols[0].Message != "generic" {
		t.Errorf("a mount too young to have been sampled convicted its driver: %q", vols[0].Message)
	}
}

// Finding 6. A driver whose reporting claims all sit on nodes we could not
// reach would otherwise be judged on whatever handful remained visible.
func TestDriverIsNotConvictedWhileAnyOfItsClaimsAreUnknown(t *testing.T) {
	vols := []model.Volume{
		{Namespace: "a", Name: "visible", Provisioner: "csi-vxflexos.dellemc.com",
			Status: model.StatusUnreported, Message: "generic"},
		{Namespace: "a", Name: "on-dead-node", Provisioner: "csi-vxflexos.dellemc.com",
			Status: model.StatusError, Message: "node n2 could not be scraped: timed out"},
	}
	mounts := settledMounts("a/visible", "a/on-dead-node")

	annotateSilentDrivers(vols, mounts, time.Now())

	if vols[0].Message != "generic" {
		t.Errorf("driver convicted while part of the fleet was unreachable: %q", vols[0].Message)
	}
}

// Finding 9. The Kubernetes version is display-only and changes about as often
// as a cluster is upgraded, so asking every cycle bought nothing but a round
// trip per cluster per minute.
func TestServerVersionIsCachedBetweenCycles(t *testing.T) {
	fake := &countingDiscovery{version: "v1.29.4"}
	c := New(nil, config.Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	cl := &cluster.Cluster{Name: "prod", Client: fake}
	now := time.Now()

	for i := 0; i < 5; i++ {
		if got := c.serverVersion(cl, now.Add(time.Duration(i)*time.Minute)); got != "v1.29.4" {
			t.Fatalf("version = %q", got)
		}
	}
	if fake.calls != 1 {
		t.Errorf("asked the API server %d times in 5 cycles, want 1", fake.calls)
	}

	// Past the TTL it refreshes, so an upgraded cluster corrects itself.
	c.serverVersion(cl, now.Add(versionTTL+time.Minute))
	if fake.calls != 2 {
		t.Errorf("calls = %d after the TTL expired, want 2", fake.calls)
	}
}

// countingDiscovery is a client that only knows how to answer ServerVersion,
// and counts how often it is asked.
type countingDiscovery struct {
	kubernetes.Interface
	version string
	calls   int
}

func (c *countingDiscovery) Discovery() discovery.DiscoveryInterface {
	return &countingVersion{parent: c}
}

type countingVersion struct {
	discovery.DiscoveryInterface
	parent *countingDiscovery
}

func (c *countingVersion) ServerVersion() (*k8sversion.Info, error) {
	c.parent.calls++
	return &k8sversion.Info{GitVersion: c.parent.version}, nil
}
