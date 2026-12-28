package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/buildpush"
	"github.com/shpyrd-io/shpyrd/pkg/buildtrust"
	"github.com/shpyrd-io/shpyrd/pkg/gitauth"
)

// Dockerfile builds run as Kubernetes Jobs of three steps, one after the
// other: an init container fetches the source (uploaded archive or git
// clone) into an emptyDir; a second init container, rootless BuildKit,
// builds it with a local context and writes the image as an OCI layout
// into an output volume, holding no registry credential; the pod's
// container, the push step, reads that layout as data and uploads it to the
// repository and tag the controller fixed, with the registry credential
// only it mounts. The push step writes the image and revision to its
// termination message; on failure Kubernetes puts the log tail there
// instead (FallbackToLogsOnError), which is what the user sees as the
// reason.

const (
	buildContainer = "build"
	fetchContainer = "fetch"
	pushContainer  = "push"
	workspaceDir   = "/workspace"

	// outputDir holds the OCI layout BuildKit writes (layoutDir) and the
	// push step reads: the one volume the two share.
	outputDir = "/output"
	layoutDir = outputDir + "/image"
	// reportDir holds the revision the fetch step records, for the push
	// step to report. BuildKit does not mount it.
	reportDir = "/report"
	// registryAuthDir is where the push step finds the registry's
	// dockerconfigjson.
	registryAuthDir = "/registry-auth"

	// History kept per app, like kpack's build history limits.
	successfulBuildsKept = 10
	failedBuildsKept     = 5
)

// buildResult is what the push step reports on success (a Job created
// before the push step existed has its build container report the same).
type buildResult struct {
	Image    string `json:"image"`
	Revision string `json:"revision,omitempty"`
}

// buildDigest is a sha256 image digest.
var buildDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// buildPushImageUnset is what a Dockerfile build says when the platform does
// not know the image of its push step.
const buildPushImageUnset = "The platform is not set up to save the images of Dockerfile builds: the image that does it is not configured (SHPYRD_BUILD_PUSH_IMAGE). The platform's operator sets it; then deploy again."

// buildReportRefused is what a build says when its result does not name the
// image the platform asked it to save.
const buildReportRefused = "The build finished, but its result is not the image the platform asked it to save for this project: a fault of the platform, not of the app. Deploying again usually passes. " + buildLogHint

// jobRepository is the repository a build Job was created to push to: the
// push step's flag, or, in a Job of the shape before the push step, the
// build container's environment. "" when the Job names none.
func jobRepository(job *batchv1.Job) string {
	for _, c := range job.Spec.Template.Spec.Containers {
		switch c.Name {
		case pushContainer:
			for i, a := range c.Args {
				if a == "--repository" && i+1 < len(c.Args) {
					return c.Args[i+1]
				}
			}
		case buildContainer:
			for _, e := range c.Env {
				if e.Name == "IMAGE_REPO" {
					return e.Value
				}
			}
		}
	}
	return ""
}

// reportingStep is the step whose report ends a build: the push step, or the
// build container of a Job of the previous shape.
func reportingStep(job *batchv1.Job) string {
	for _, c := range job.Spec.Template.Spec.Containers {
		if c.Name == pushContainer {
			return pushContainer
		}
	}
	return buildContainer
}

// acceptedResult reads a step's report and accepts it only when it names the
// repository the Job was created to push to, by a sha256 digest, with a
// revision that is a plain label.
func acceptedResult(job *batchv1.Job, report string) (*buildResult, bool) {
	var res buildResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(report)), &res); err != nil || res.Image == "" {
		return nil, false
	}
	repo := jobRepository(job)
	digest, ok := strings.CutPrefix(res.Image, repo+"@")
	if repo == "" || !ok || !buildDigest.MatchString(digest) || !buildpush.ValidRevision(res.Revision) {
		return nil, false
	}
	return &res, true
}

// reconcileDockerfileBuild makes sure a Job exists for the current source and
// build settings and reports its state.
func (r *AppReconciler) reconcileDockerfileBuild(ctx context.Context, app *shpyrdv1.App, git gitauth.Build) (buildState, error) {
	var jobs batchv1.JobList
	if err := r.List(ctx, &jobs, client.InNamespace(app.Namespace), client.MatchingLabels{shpyrdv1.LabelApp: app.Name}); err != nil {
		return buildState{}, fmt.Errorf("list builds: %w", err)
	}
	builds := buildJobs(jobs.Items)
	key := buildKey(app)

	var latest *batchv1.Job
	if len(builds) > 0 {
		latest = &builds[len(builds)-1]
	}
	if latest == nil || latest.Annotations[shpyrdv1.AnnotationBuildKey] != key {
		// No build starts without the image of its push step.
		if r.Config.BuildPushImage == "" {
			return buildState{Ready: "False", Message: buildPushImageUnset, LatestImage: lastImage(builds), LatestBuild: app.Status.LatestBuild}, nil
		}
		// No build starts while the registry is in maintenance: the push
		// would be refused.
		if r.registryInMaintenance(ctx) {
			return heldBuild(app, lastImage(builds)), nil
		}
		n := 1
		if latest != nil {
			n = buildNumber(latest) + 1
		}
		job, err := r.Config.desiredBuildJob(app, n, key, git)
		if err != nil {
			return buildState{}, err
		}
		if err := controllerutil.SetControllerReference(app, job, r.Scheme); err != nil {
			return buildState{}, err
		}
		if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
			return buildState{}, fmt.Errorf("create build job: %w", err)
		}
		// Only stop older builds once their replacement exists.
		if err := r.reconcileSupersededBuilds(ctx, app, builds); err != nil {
			return buildState{}, err
		}
		r.Recorder.Eventf(app, corev1.EventTypeNormal, "BuildRequested", "started Dockerfile build %s", job.Name)
		return buildState{LatestBuild: job.Name, Ready: "Unknown", Message: "build pending", LatestImage: lastImage(builds)}, nil
	}

	if err := r.reconcileSupersededBuilds(ctx, app, builds[:len(builds)-1]); err != nil {
		return buildState{}, err
	}
	st := buildState{LatestBuild: latest.Name, Ready: "Unknown", Message: "building"}
	switch {
	case latest.Annotations[shpyrdv1.AnnotationBuildImage] != "":
		st.Ready, st.LatestImage = "True", latest.Annotations[shpyrdv1.AnnotationBuildImage]
		st.Revision = latest.Annotations[shpyrdv1.AnnotationBuildRevision]
	case latest.Annotations[shpyrdv1.AnnotationBuildFailure] != "":
		st.Ready, st.Message = "False", latest.Annotations[shpyrdv1.AnnotationBuildFailure]
		st.LatestImage = lastImage(builds[:len(builds)-1])
	case latest.Status.Succeeded > 0:
		res, msg := r.buildOutcome(ctx, latest)
		if res == nil {
			st.Ready, st.Message = "False", firstNonEmpty(msg, "build finished without reporting an image")
			if err := r.annotateJob(ctx, latest, map[string]string{shpyrdv1.AnnotationBuildFailure: st.Message, shpyrdv1.AnnotationBuildFailedStep: reportingStep(latest)}); err != nil {
				return st, err
			}
			st.LatestImage = lastImage(builds[:len(builds)-1])
			break
		}
		if err := r.annotateJob(ctx, latest, map[string]string{
			shpyrdv1.AnnotationBuildImage:    res.Image,
			shpyrdv1.AnnotationBuildRevision: res.Revision,
		}); err != nil {
			return st, err
		}
		st.Ready, st.LatestImage, st.Revision = "True", res.Image, res.Revision
		r.Recorder.Eventf(app, corev1.EventTypeNormal, "BuildSucceeded", "%s pushed %s", latest.Name, shortImage(res.Image))
	case JobFailed(latest):
		_, msg := r.buildOutcome(ctx, latest)
		st.Ready, st.Message = "False", firstNonEmpty(msg, JobFailureMessage(latest))
		if err := r.annotateJob(ctx, latest, r.failedJobAnnotations(ctx, app, latest, st.Message)); err != nil {
			return st, err
		}
		st.LatestImage = lastImage(builds[:len(builds)-1])
		r.Recorder.Eventf(app, corev1.EventTypeWarning, "BuildFailed", "%s: %s", latest.Name, st.Message)
	default:
		st.LatestImage = lastImage(builds[:len(builds)-1])
		if latest.Status.Active > 0 {
			st.Message = "building " + latest.Name
			break
		}
		// A quota refusal does not clear by waiting: the build fails now,
		// in words, rather than at its deadline 30 minutes on (#117).
		msg, by := r.jobRefusal(ctx, latest, "The build")
		if by != refusedQuota && by != refusedPlatform {
			break
		}
		if err := r.stopBuildJob(ctx, latest, msg); err != nil {
			return st, err
		}
		st.Ready, st.Message = "False", msg
		r.Recorder.Eventf(app, corev1.EventTypeWarning, "BuildFailed", "%s: %s", latest.Name, msg)
	}
	if err := r.pruneBuildJobs(ctx, builds); err != nil {
		return st, err
	}
	return st, nil
}

// buildJobs returns the app's build Jobs sorted by build number.
func buildJobs(items []batchv1.Job) []batchv1.Job {
	var out []batchv1.Job
	for _, j := range items {
		if _, ok := j.Labels[shpyrdv1.LabelBuildNumber]; ok && j.DeletionTimestamp == nil {
			out = append(out, j)
		}
	}
	sort.Slice(out, func(i, k int) bool { return buildNumber(&out[i]) < buildNumber(&out[k]) })
	return out
}

func buildNumber(j *batchv1.Job) int {
	n, _ := strconv.Atoi(j.Labels[shpyrdv1.LabelBuildNumber])
	return n
}

// lastImage is the newest image among finished builds.
func lastImage(builds []batchv1.Job) string {
	for i := len(builds) - 1; i >= 0; i-- {
		if img := builds[i].Annotations[shpyrdv1.AnnotationBuildImage]; img != "" {
			return img
		}
	}
	return ""
}

// JobFailed reports terminal Job failure, independently of failed pod counts.
func JobFailed(j *batchv1.Job) bool {
	for _, c := range j.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// JobFailureMessage describes a terminal failure even when no pod was
// created: in words of the build, never the Job controller's own ("Job has
// reached the specified backoff limit").
func JobFailureMessage(j *batchv1.Job) string {
	for _, c := range j.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue && c.Reason == "DeadlineExceeded" {
			return buildDeadlineMessage
		}
	}
	return "The Dockerfile build failed. " + buildLogHint
}

// buildDeadline is how long a Dockerfile build may run; past it the build
// is stopped and says so. Production hit it four times in October 2026,
// each a build that would not have finished.
const buildDeadline = 30 * time.Minute

// buildDeadlineMessage is what a build stopped at the deadline says.
var buildDeadlineMessage = fmt.Sprintf("The build did not finish within %d minutes and was stopped. A wait for a machine counts: deploy again if there was one, or make the build faster: fewer or lighter steps, a multi-stage Dockerfile. %s", int(buildDeadline.Minutes()), buildLogHint)

// reconcileSupersededBuilds preserves completed outcomes and stops older pending
// or active builds. Suspended Jobs retain their history without consuming quota.
func (r *AppReconciler) reconcileSupersededBuilds(ctx context.Context, app *shpyrdv1.App, builds []batchv1.Job) error {
	for i := range builds {
		job := &builds[i]
		if job.Annotations[shpyrdv1.AnnotationBuildImage] != "" || job.Annotations[shpyrdv1.AnnotationBuildFailure] != "" {
			continue
		}
		switch {
		case JobFailed(job):
			_, msg := r.buildOutcome(ctx, job)
			if err := r.annotateJob(ctx, job, r.failedJobAnnotations(ctx, app, job, firstNonEmpty(msg, JobFailureMessage(job)))); err != nil {
				return err
			}
		case job.Status.Succeeded > 0:
			res, msg := r.buildOutcome(ctx, job)
			ann := map[string]string{shpyrdv1.AnnotationBuildFailure: firstNonEmpty(msg, "build finished without reporting an image"), shpyrdv1.AnnotationBuildFailedStep: reportingStep(job)}
			if res != nil {
				ann = map[string]string{shpyrdv1.AnnotationBuildImage: res.Image, shpyrdv1.AnnotationBuildRevision: res.Revision}
			}
			if err := r.annotateJob(ctx, job, ann); err != nil {
				return err
			}
		default:
			if err := r.stopBuildJob(ctx, job, "The build was superseded by a newer build."); err != nil {
				return err
			}
		}
	}
	return nil
}

// overlayNeedsDockerfile is what a buildpacks build with an overlay is
// told: the files laid over the source go with a Dockerfile build.
const overlayNeedsDockerfile = "The files laid over the source (the catalog entry's overlay) go with a Dockerfile build: the buildpacks builder reads one source. Set build.strategy: dockerfile, or deploy without the overlay."

// buildKey identifies the source and build settings a Job builds.
func buildKey(app *shpyrdv1.App) string {
	h := sha256.New()
	if src := app.Spec.Source; src != nil {
		switch {
		case src.Blob != nil:
			h.Write([]byte("blob:" + firstNonEmpty(src.Blob.SHA256, src.Blob.URL)))
		case src.Git != nil:
			// The pinned commit: a new commit of the branch is a new build.
			h.Write([]byte("git:" + src.Git.URL + "#" + app.BuildRevision()))
		}
		h.Write([]byte("subpath:" + src.SubPath))
		if src.Overlay != nil {
			h.Write([]byte("overlay:" + firstNonEmpty(src.Overlay.SHA256, src.Overlay.URL)))
		}
	}
	if b := app.Spec.Build; b != nil {
		raw, _ := json.Marshal(b)
		h.Write(raw)
	}
	// A redeploy of the same source builds again.
	h.Write([]byte("rebuild:" + app.Annotations[shpyrdv1.AnnotationRebuildAt]))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// buildOutcome reads the termination message of the step that ends the
// build: the push step's JSON result on success, the log tail of the step
// that failed otherwise. A Job of the shape before the push step has its
// build container report instead, and is read the same way.
func (r *AppReconciler) buildOutcome(ctx context.Context, job *batchv1.Job) (*buildResult, string) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(job.Namespace), client.MatchingLabels{shpyrdv1.LabelBuild: job.Name}); err != nil || len(pods.Items) == 0 {
		return nil, ""
	}
	sort.Slice(pods.Items, func(i, k int) bool {
		return pods.Items[i].CreationTimestamp.After(pods.Items[k].CreationTimestamp.Time)
	})
	pod := pods.Items[0]
	for _, cs := range pod.Status.InitContainerStatuses {
		t := cs.State.Terminated
		if t == nil || t.ExitCode == 0 {
			continue
		}
		switch cs.Name {
		case buildContainer:
			if t.Reason == "OOMKilled" {
				return nil, buildOutOfMemory("building the image", buildMemoryLimit)
			}
			return nil, describeBuildFailure("dockerfile", t.Message)
		default:
			if t.Reason == "OOMKilled" {
				return nil, buildOutOfMemory("fetching the source", buildFetchMemoryLimit)
			}
			return nil, describeBuildFailure("prepare", t.Message)
		}
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if (cs.Name != buildContainer && cs.Name != pushContainer) || cs.State.Terminated == nil {
			continue
		}
		t := cs.State.Terminated
		if t.ExitCode == 0 {
			if res, ok := acceptedResult(job, t.Message); ok {
				return res, ""
			}
			if strings.TrimSpace(t.Message) == "" {
				return nil, "build finished without reporting an image"
			}
			return nil, buildReportRefused
		}
		if cs.Name == pushContainer {
			return nil, describeBuildFailure("push", t.Message)
		}
		if t.Reason == "OOMKilled" {
			return nil, buildOutOfMemory("building the image", buildMemoryLimit)
		}
		return nil, describeBuildFailure("dockerfile", t.Message)
	}
	return nil, ""
}

// failedJobAnnotations is what a failed build Job records: why, and the end
// of the failed step's output (the termination message holds its last
// lines), masked, for when the log is gone.
func (r *AppReconciler) failedJobAnnotations(ctx context.Context, app *shpyrdv1.App, job *batchv1.Job, msg string) map[string]string {
	ann := map[string]string{shpyrdv1.AnnotationBuildFailure: msg}
	step, out := r.failedJobOutput(ctx, job)
	if kept := keptOutput(out); kept != "" {
		ann[shpyrdv1.AnnotationBuildOutput] = r.buildMasker(ctx, app).Line(kept)
		ann[shpyrdv1.AnnotationBuildFailedStep] = step
	}
	return ann
}

// failedJobOutput is the failed step of a build Job's latest instance and
// what it printed last, as the runtime kept it in the termination message;
// "" when the instance is gone.
func (r *AppReconciler) failedJobOutput(ctx context.Context, job *batchv1.Job) (step, out string) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(job.Namespace), client.MatchingLabels{shpyrdv1.LabelBuild: job.Name}); err != nil || len(pods.Items) == 0 {
		return "", ""
	}
	sort.Slice(pods.Items, func(i, k int) bool {
		return pods.Items[i].CreationTimestamp.After(pods.Items[k].CreationTimestamp.Time)
	})
	pod := pods.Items[0]
	for _, cs := range append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
		if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
			name := cs.Name
			if name == fetchContainer {
				name = "prepare"
			}
			return name, t.Message
		}
	}
	return "", ""
}

func (r *AppReconciler) annotateJob(ctx context.Context, job *batchv1.Job, ann map[string]string) error {
	patch := client.MergeFrom(job.DeepCopy())
	job.Annotations = mergeMaps(job.Annotations, ann)
	if err := r.Patch(ctx, job, patch); err != nil {
		return fmt.Errorf("annotate build job: %w", err)
	}
	return nil
}

// stopBuildJob records a failed or superseded build and suspends its Job,
// stopping existing instances and preventing new ones.
func (r *AppReconciler) stopBuildJob(ctx context.Context, job *batchv1.Job, msg string) error {
	// Retry if the Job changed since listing, rather than suspend a build
	// that completed concurrently.
	patch := client.MergeFromWithOptions(job.DeepCopy(), client.MergeFromWithOptimisticLock{})
	job.Annotations = mergeMaps(job.Annotations, map[string]string{shpyrdv1.AnnotationBuildFailure: msg})
	job.Spec.Suspend = ptr.To(true)
	if err := r.Patch(ctx, job, patch); err != nil {
		return fmt.Errorf("stop build job: %w", err)
	}
	return nil
}

// pruneBuildJobs deletes old finished builds beyond the history limits; the
// newest build is always kept.
func (r *AppReconciler) pruneBuildJobs(ctx context.Context, builds []batchv1.Job) error {
	if len(builds) == 0 {
		return nil
	}
	var succeeded, failed []batchv1.Job
	for _, j := range builds[:len(builds)-1] {
		switch {
		case j.Annotations[shpyrdv1.AnnotationBuildImage] != "":
			succeeded = append(succeeded, j)
		case j.Annotations[shpyrdv1.AnnotationBuildFailure] != "" || JobFailed(&j):
			failed = append(failed, j)
		}
	}
	del := func(list []batchv1.Job, keep int) error {
		for len(list) > keep {
			j := list[0]
			list = list[1:]
			if err := r.Delete(ctx, &j, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
		return nil
	}
	if err := del(succeeded, successfulBuildsKept); err != nil {
		return err
	}
	return del(failed, failedBuildsKept)
}

// buildJobName names build n of an app.
func buildJobName(app *shpyrdv1.App, n int) string { return fmt.Sprintf("%s-build-%d", app.Name, n) }

// desiredBuildJob builds the Job for build number n.
func (c Config) desiredBuildJob(app *shpyrdv1.App, n int, key string, git gitauth.Build) (*batchv1.Job, error) {
	name := buildJobName(app, n)
	labels := mergeMaps(commonLabels(app), map[string]string{shpyrdv1.LabelBuildNumber: strconv.Itoa(n)})
	podLabels := mergeMaps(commonLabels(app), map[string]string{shpyrdv1.LabelBuild: name})
	uid := ptr.To[int64](1000)
	unconfined := &corev1.SecurityContext{
		RunAsUser:  uid,
		RunAsGroup: uid,
		// Rootless BuildKit needs user namespaces and setuid newuidmap, so
		// the usual restrictions (seccomp, AppArmor, no privilege
		// escalation) cannot apply. It still runs unprivileged.
		SeccompProfile:  &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined},
		AppArmorProfile: &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined},
	}

	if c.BuildPushImage == "" {
		return nil, errors.New(buildPushImageUnset)
	}
	contextDir := workspaceDir + "/src"
	if sub := path.Clean("/" + app.Spec.Source.SubPath); sub != "/" {
		contextDir += sub
	}
	repo, err := c.imageTag(app)
	if err != nil {
		return nil, err
	}
	// BuildKit holds no registry credential and writes no registry: it
	// leaves the image as an OCI layout in the output volume, and the push
	// step uploads it.
	args := []string{
		"build",
		"--progress", "plain",
		"--frontend", "dockerfile.v0",
		"--local", "context=" + contextDir,
		"--local", "dockerfile=" + contextDir,
		"--opt", "filename=" + dockerfilePath(app),
		"--output", "type=oci,tar=false,dest=" + layoutDir,
	}
	if b := app.Spec.Build; b != nil {
		if b.Target != "" {
			args = append(args, "--opt", "target="+b.Target)
		}
		for _, e := range b.Env {
			args = append(args, "--opt", "build-arg:"+e.Name+"="+e.Value)
		}
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   app.Namespace,
			Labels:      labels,
			Annotations: map[string]string{shpyrdv1.AnnotationBuildKey: key},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:          ptr.To[int32](0),
			ActiveDeadlineSeconds: ptr.To(int64(buildDeadline / time.Second)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: podLabels,
					// The autoscaler does not take away the node of a running
					// build: the Job is not tried again.
					Annotations: map[string]string{safeToEvict: "false"},
				},
				Spec: corev1.PodSpec{
					RestartPolicy:      corev1.RestartPolicyNever,
					EnableServiceLinks: ptr.To(false),
					// The build talks to no API of the cluster.
					AutomountServiceAccountToken: ptr.To(false),
					NodeSelector:                 c.dockerfileNodeSelector(), // shpyrd-spec-013
					Tolerations:                  c.dockerfileTolerations(),
					// Outside the workspace's ceiling (#243), bounded by the
					// limits below instead.
					PriorityClassName: BuildPriorityClass,
					// The output BuildKit (uid 1000) writes is read by the
					// push step, which runs as another user.
					SecurityContext: &corev1.PodSecurityContext{FSGroup: uid},
					InitContainers: []corev1.Container{{
						Name:    fetchContainer,
						Image:   c.BuildKitImage,
						Command: []string{"sh", "-ec", c.fetchScript(app, git)},
						// Small requests for scheduling, a limit for protection: a
						// shallow clone of a large repository can need a few
						// hundred MiB.
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("10m"),
								corev1.ResourceMemory: resource.MustParse("64Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse(buildFetchCPULimit),
								corev1.ResourceMemory: resource.MustParse(buildFetchMemoryLimit),
							},
						},
						SecurityContext: &corev1.SecurityContext{RunAsUser: uid, RunAsGroup: uid, AllowPrivilegeEscalation: ptr.To(false)},
						VolumeMounts: append([]corev1.VolumeMount{
							{Name: "workspace", MountPath: workspaceDir},
							{Name: "report", MountPath: reportDir},
						}, gitAuthMounts(git)...),
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
					}, {
						Name:    buildContainer,
						Image:   c.BuildKitImage,
						Command: []string{"buildctl-daemonless.sh"},
						Args:    args,
						Env: append([]corev1.EnvVar{
							{Name: "BUILDKITD_FLAGS", Value: "--oci-worker-no-process-sandbox"},
						}, c.trustEnv()...),
						// The requests place the build on a machine
						// (build_resources.go); the limits are its hard
						// ceiling, since the workspace's no longer counts it
						// (#243).
						Resources: corev1.ResourceRequirements{
							Requests: buildRequests(),
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse(buildCPULimit),
								corev1.ResourceMemory: resource.MustParse(buildMemoryLimit),
							},
						},
						SecurityContext: unconfined,
						VolumeMounts: append([]corev1.VolumeMount{
							{Name: "workspace", MountPath: workspaceDir},
							{Name: "buildkit", MountPath: "/home/user/.local/share/buildkit"},
							{Name: "build-output", MountPath: outputDir},
						}, c.trustMounts()...),
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
					}},
					Containers:       []corev1.Container{c.pushStep(repo, fmt.Sprintf("b%d", n))},
					ImagePullSecrets: c.imagePullSecrets(),
					Volumes: append(append([]corev1.Volume{
						{Name: "workspace", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: "buildkit", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: "build-output", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: "report", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					}, c.pushAuthVolumes()...), append(c.trustVolumes(), gitAuthVolumes(git)...)...),
				},
			},
		},
	}
	return job, nil
}

// The push step's own ceiling: it streams the image's files to the
// registry and holds no more than a few buffers.
const (
	pushMemoryLimit = "512Mi"
	pushCPULimit    = "1"
)

// pushStep is the step that saves the build's image: the platform's
// own image runs `build-push` directly, with no shell, reads the layout
// BuildKit left in the output volume and the revision the fetch step
// recorded, and uploads to the repository and tag fixed here. It is the
// only container that mounts the registry's credential, and runs once
// BuildKit has ended.
func (c Config) pushStep(repo, tag string) corev1.Container {
	args := []string{
		"build-push",
		"--layout", layoutDir,
		"--repository", repo,
		"--tag", tag,
		"--revision-file", reportDir + "/revision",
		"--termination-log", "/dev/termination-log",
	}
	mounts := []corev1.VolumeMount{
		{Name: "build-output", MountPath: outputDir, ReadOnly: true},
		{Name: "report", MountPath: reportDir, ReadOnly: true},
	}
	if c.RegistrySecret != "" {
		args = append(args, "--docker-config", registryAuthDir+"/config.json")
		mounts = append(mounts, corev1.VolumeMount{Name: "registry-auth", MountPath: registryAuthDir, ReadOnly: true})
	}
	// Only an external registry without TLS is pushed to over plain HTTP;
	// the in-cluster registry's certificate is trusted through the bundle.
	if c.RegistryInsecure {
		args = append(args, "--insecure")
	}
	return corev1.Container{
		Name:  pushContainer,
		Image: c.BuildPushImage,
		Args:  args,
		Env:   c.trustEnv(),
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("50m"),
				corev1.ResourceMemory: resource.MustParse("64Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(pushCPULimit),
				corev1.ResourceMemory: resource.MustParse(pushMemoryLimit),
			},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             ptr.To(true),
			RunAsUser:                ptr.To[int64](65532),
			RunAsGroup:               ptr.To[int64](65532),
			AllowPrivilegeEscalation: ptr.To(false),
			ReadOnlyRootFilesystem:   ptr.To(true),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		VolumeMounts:             append(mounts, c.trustMounts()...),
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
}

// A Dockerfile build's hard ceiling (#243): out of the workspace's quota,
// it is bounded here. Past the memory limit the build is killed and says
// so; CPU above the limit is throttled. 4Gi, since 2Gi left a Next.js
// site with Turbopack stalled at the ceiling instead of finishing.
const (
	buildMemoryLimit      = "4Gi"
	buildCPULimit         = "2"
	buildFetchMemoryLimit = "512Mi"
	buildFetchCPULimit    = "500m"
)

// buildOutOfMemory says a build passed its hard ceiling, in words.
func buildOutOfMemory(doing, limit string) string {
	return fmt.Sprintf("The build ran out of memory while %s: a build may use up to %s. Make the build lighter (fewer steps in parallel, a smaller dependency install, a multi-stage Dockerfile).", doing, limit)
}

// dockerfilePath is the Dockerfile location relative to the context.
func dockerfilePath(app *shpyrdv1.App) string {
	if app.Spec.Build != nil && app.Spec.Build.Dockerfile != "" {
		return strings.TrimPrefix(path.Clean(app.Spec.Build.Dockerfile), "/")
	}
	return "Dockerfile"
}

// gitAuthDir is where the fetch container finds <app>-git.
const gitAuthDir = "/git-auth"

// fetchScript downloads the uploaded archive or clones the git revision
// into the workspace and records the resolved revision. With a credential
// it reads it from gitAuthDir: never inlined, so a value with quotes or a
// newline cannot change the script.
func (c Config) fetchScript(app *shpyrdv1.App, git gitauth.Build) string {
	return c.sourceScript(app, git) + c.overlayScript(app)
}

// overlayScript lays the overlay over the checkout (the catalog's files
// over the upstream repository), once the source is in place; "" without
// one. The archive's digest is checked before anything is written.
func (c Config) overlayScript(app *shpyrdv1.App) string {
	ov := app.Spec.Source.Overlay
	if ov == nil {
		return ""
	}
	dst := workspaceDir + "/src"
	if app.Spec.Source.SubPath != "" {
		dst = path.Join(dst, strings.TrimPrefix(path.Clean(app.Spec.Source.SubPath), "/"))
	}
	check := ""
	if ov.SHA256 != "" {
		check = fmt.Sprintf(`echo %s | sha256sum -c - >/dev/null || { echo 'the overlay is not the archive the project names' >&2; exit 1; }
`, shellQuote(ov.SHA256+"  /tmp/overlay.tgz"))
	}
	return fmt.Sprintf(`
wget -qO /tmp/overlay.tgz %[1]s
%[2]smkdir -p %[3]s
tar xzf /tmp/overlay.tgz -C %[3]s
echo "overlay laid over the source"`, shellQuote(c.sourceURL(ov.URL)), check, dst)
}

func (c Config) sourceScript(app *shpyrdv1.App, git gitauth.Build) string {
	src := app.Spec.Source
	dst := workspaceDir + "/src"
	switch {
	case src.Blob != nil:
		return fmt.Sprintf(`mkdir -p %[1]s
wget -qO /tmp/source.tgz %[2]s
tar xzf /tmp/source.tgz -C %[1]s
printf '%%s' %[3]s > %[4]s/revision
echo "source ready"`, dst, shellQuote(c.sourceURL(src.Blob.URL)), shellQuote(src.Blob.Ref), reportDir)
	case src.Git != nil:
		url := src.Git.URL
		if git.CloneURL != "" {
			url = git.CloneURL
		}
		auth := ""
		switch git.Kind {
		case gitauth.KindToken, gitauth.KindGitHubApp:
			auth = fmt.Sprintf(`export HOME=/tmp
printf 'machine %%s login %%s password %%s\n' %[1]s "$(cat %[2]s/username)" "$(cat %[2]s/password)" > "$HOME/.netrc"
chmod 600 "$HOME/.netrc"
`, shellQuote(git.Host), gitAuthDir)
		case gitauth.KindDeployKey:
			auth = fmt.Sprintf(`cp %[1]s/ssh-privatekey /tmp/deploy-key
chmod 600 /tmp/deploy-key
export GIT_SSH_COMMAND="ssh -i /tmp/deploy-key -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=%[1]s/known_hosts"
`, gitAuthDir)
		}
		// Only with a deploy key is there a recorded host key for ssh to
		// refuse: git's output is the same without one, so the marker
		// says which it was (describeBuildFailure).
		hostKey := ""
		if git.Kind == gitauth.KindDeployKey {
			hostKey = fmt.Sprintf(`    if grep -q 'Host key verification failed' /tmp/clone.err; then echo %s >&2; fi
`, shellQuote(hostKeyChangedMarker))
		}
		// The pinned commit of a branch; the script already fetches a
		// commit that is not a branch or tag.
		rev := app.BuildRevision()
		return auth + fmt.Sprintf(`url=%[1]s
rev=%[2]s
if git clone --quiet --depth 1 --branch "$rev" "$url" %[3]s 2>/tmp/clone.err; then :; else
  if grep -qiE 'authentication|could not read|permission denied|repository not found|host key verification' /tmp/clone.err; then
    cat /tmp/clone.err >&2
%[5]s    exit 1
  fi
  # not a branch or tag: fetch the commit
  git init --quiet %[3]s
  git -C %[3]s fetch --quiet --depth 1 "$url" "$rev"
  git -C %[3]s checkout --quiet FETCH_HEAD
fi
git -C %[3]s rev-parse HEAD > %[4]s/revision
echo "source ready at $(cat %[4]s/revision)"`, shellQuote(url), shellQuote(rev), dst, reportDir, hostKey)
	}
	return "echo 'no source'; exit 1"
}

// shellQuote single-quotes s for POSIX sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// The project's git credential for the fetch container only: the build's
// RUN steps never see it.
func gitAuthMounts(git gitauth.Build) []corev1.VolumeMount {
	if git.Secret == nil {
		return nil
	}
	return []corev1.VolumeMount{{Name: "git-auth", MountPath: gitAuthDir, ReadOnly: true}}
}

func gitAuthVolumes(git gitauth.Build) []corev1.Volume {
	if git.Secret == nil {
		return nil
	}
	// Optional: a credential removed between the Job and its pod fails the
	// clone at once rather than holding the pod in ContainerCreating.
	return []corev1.Volume{{Name: "git-auth", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		SecretName: git.Secret.Name, DefaultMode: ptr.To[int32](0o440), Optional: ptr.To(true),
	}}}}
}

// The trust bundle (RFC-0059) for BuildKit and the push step: both are Go
// programs, so SSL_CERT_FILE makes them trust the in-cluster registry's
// certificate along with the public roots the bundle carries.
func (c Config) trustEnv() []corev1.EnvVar {
	if c.CABundle == "" {
		return nil
	}
	return []corev1.EnvVar{{Name: buildtrust.EnvVar, Value: buildtrust.MountPath + "/" + buildtrust.BundleKey}}
}

func (c Config) trustMounts() []corev1.VolumeMount {
	if c.CABundle == "" {
		return nil
	}
	return []corev1.VolumeMount{{Name: buildtrust.VolumeName, MountPath: buildtrust.MountPath, ReadOnly: true}}
}

func (c Config) trustVolumes() []corev1.Volume {
	if c.CABundle == "" {
		return nil
	}
	return []corev1.Volume{{Name: buildtrust.VolumeName, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: c.CABundle},
	}}}}
}

// The registry's dockerconfigjson Secret, mounted only by the push step.
func (c Config) pushAuthVolumes() []corev1.Volume {
	if c.RegistrySecret == "" {
		return nil
	}
	return []corev1.Volume{{Name: "registry-auth", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		SecretName: c.RegistrySecret,
		Items:      []corev1.KeyToPath{{Key: corev1.DockerConfigJsonKey, Path: "config.json"}},
	}}}}
}
