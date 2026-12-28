package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	shpyrdv1 "github.com/shpyrd-io/shpyrd/api/v1alpha1"
	"github.com/shpyrd-io/shpyrd/pkg/ids"
	"github.com/shpyrd-io/shpyrd/pkg/install"
	"github.com/shpyrd-io/shpyrd/pkg/project"
	"github.com/shpyrd-io/shpyrd/pkg/projectarchive"
)

func (s *Server) restoreProjectArchive(c *gin.Context) {
	app, ok := s.loadApp(c)
	if !ok {
		return
	}
	if !s.acquireArchiveRequest(c, app.Namespace) {
		return
	}
	defer s.releaseArchiveRequest(app.Namespace)
	ctx, cancel := context.WithTimeout(c.Request.Context(), time.Hour)
	defer cancel()
	if _, err := s.readProjectArchive(ctx, app.Namespace); !apierrors.IsNotFound(err) {
		if err == nil {
			err = errors.New("project has an unfinished operation; recover it before uploading another archive")
		}
		abort(c, http.StatusConflict, err)
		return
	}
	// Raw tgz upload; multipart buffering would duplicate a large upload in
	// RAM or in another temporary file. Validate everything before pausing.
	b, err := projectarchive.Read(ctx, "", http.MaxBytesReader(c.Writer, c.Request.Body, projectarchive.DefaultLimit+(1<<30)), projectarchive.DefaultLimit)
	if err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	defer b.Close()
	m, err := validateProjectArchive(ctx, b)
	if err != nil {
		abort(c, http.StatusBadRequest, err)
		return
	}
	// A source the archive does not carry is judged as a deploy of it is.
	if src := m.Spec.Source; m.SourceEntry == "" && src != nil && src.Blob != nil {
		if err := s.vetBlob(src.Blob); err != nil {
			abort(c, http.StatusBadRequest, err)
			return
		}
	}
	// An archive that moves the project to another GitHub repository: the
	// same check as a deploy to it (RFC-0054).
	linked, ok := s.archiveGitHubAccess(c, app, m)
	if !ok {
		return
	}
	original, err := s.projectArchiveMetadata(ctx, app)
	if err != nil {
		abort(c, http.StatusConflict, err)
		return
	}
	if err := s.checkExposure(ctx, s.workspaceOfApp(ctx, app), app.Spec.Exposure, m.Spec.Exposure); err != nil {
		exposureError(c, err)
		return
	}
	if err := s.checkArchiveCompatibility(ctx, app, original, m); err != nil {
		abort(c, http.StatusConflict, err)
		return
	}
	if !s.vetArchiveBuckets(c, app, m) {
		return
	}
	op, err := s.beginProjectArchive(ctx, app, "restore", original)
	if err != nil {
		abort(c, http.StatusConflict, err)
		return
	}
	if err := s.runProjectRestore(ctx, app, op, b, m, linked); err != nil {
		recovery, stop := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
		defer stop()
		var recoveryErr error
		if op.canRollback() {
			recoveryErr = s.rollbackProjectArchive(recovery, app, op)
		}
		if recoveryErr != nil {
			op.State = projectarchive.TransactionState{Phase: "recovery-required", Error: recoveryErr.Error()}
			_ = s.saveProjectArchive(recovery, app.Namespace, op)
		}
		abort(c, http.StatusBadGateway, errors.Join(err, recoveryErr))
		return
	}
	s.audit(c, project.SlugOf(app), "project.restore", project.SlugOf(app), "restored a portable project archive")
	c.JSON(http.StatusOK, gin.H{"status": "restored", "warnings": op.Warnings})
}

func (s *Server) checkArchiveCompatibility(ctx context.Context, app *shpyrdv1.App, original, restored *projectArchiveMetadata) error {
	if rolloutInProgress(app) {
		return errors.New("wait for the current deployment to finish before restoring")
	}
	if err := validateDeployRequest(&DeployRequest{Build: restored.Spec.Build, Processes: restored.Spec.Processes, Env: restored.Spec.Env, Exposure: restored.Spec.Exposure}); err != nil {
		return err
	}
	for key := range restored.Config {
		if err := ValidateEnvName(key); err != nil {
			return err
		}
	}
	for key := range restored.Globals {
		if err := ValidateEnvName(key); err != nil {
			return err
		}
	}
	volumes := map[string]archivedVolume{}
	for _, v := range restored.Volumes {
		volumes[v.Name] = v
	}
	databases := map[string]archivedDatabase{}
	for _, pg := range restored.Databases {
		databases[pg.Name] = pg
	}
	for _, v := range original.Volumes {
		if _, ok := volumes[v.Name]; !ok {
			return fmt.Errorf("archive does not contain existing volume %s; restore into an empty project instead", v.Name)
		}
	}
	for _, pg := range original.Databases {
		want, ok := databases[pg.Name]
		if !ok {
			return fmt.Errorf("archive does not contain existing database %s; restore into an empty project instead", pg.Name)
		}
		if firstNonEmpty(want.Spec.Version, "17") != firstNonEmpty(pg.Spec.Version, "17") {
			return fmt.Errorf("database %s needs the same PostgreSQL major version", pg.Name)
		}
	}
	for name, p := range restored.Spec.Processes {
		for _, mount := range p.Volumes {
			if _, ok := volumes[mount.Name]; !ok {
				return fmt.Errorf("process %s refers to missing volume %s", name, mount.Name)
			}
		}
	}
	buckets := map[string]archivedBucket{}
	for _, b := range restored.Buckets {
		buckets[b.Name] = b
	}
	for _, binding := range restored.Spec.Bindings {
		switch {
		case strings.EqualFold(binding.Kind, "postgres"):
			if _, ok := databases[binding.Name]; !ok {
				return fmt.Errorf("missing database binding %s", binding.Name)
			}
		case strings.EqualFold(binding.Kind, "objectbucket"):
			if _, ok := buckets[binding.Name]; !ok {
				return fmt.Errorf("missing bucket binding %s", binding.Name)
			}
		default:
			return fmt.Errorf("unsupported archived binding kind %s", binding.Kind)
		}
	}
	var extra resource.Quantity
	oldV := map[string]bool{}
	for _, v := range original.Volumes {
		oldV[v.Name] = true
	}
	// Counted as the disks they become: a restored disk is rounded to the
	// provider minimum like a new one (shared folders are file systems,
	// with no minimum), and so is a database's data volume.
	for _, v := range restored.Volumes {
		if !oldV[v.Name] {
			extra.Add(s.restoredVolumeSize(v.Spec))
		}
	}
	oldPG := map[string]bool{}
	for _, pg := range original.Databases {
		oldPG[pg.Name] = true
	}
	for _, pg := range restored.Databases {
		if !oldPG[pg.Name] {
			extra.Add(s.databaseDiskSize(pg.Spec.Storage))
		}
	}
	// The buckets the restore adds, with their caps (storage plan step 5).
	oldB := map[string]bool{}
	for _, b := range original.Buckets {
		oldB[b.Name] = true
	}
	ch := change{project: app.Spec.Slug, storage: extra, newDisk: extra.Sign() > 0}
	for _, b := range restored.Buckets {
		if oldB[b.Name] {
			continue
		}
		ch.buckets++
		if b.Spec.MaxBytes != nil {
			ch.objectStorage.Add(*b.Spec.MaxBytes)
			if b.Spec.MaxBytes.Cmp(ch.bucketCap) > 0 {
				ch.bucketCap = *b.Spec.MaxBytes
			}
		}
	}
	ws := s.workspaceOfApp(ctx, app)
	after := app.DeepCopy()
	after.Spec = restored.Spec
	after.Spec.ID = app.Spec.ID
	after.Spec.Slug = app.Spec.Slug
	ch.app = after
	// Judged as one change: the disks and buckets the restore adds and the
	// App as it comes back; the restore itself writes later, step by step.
	return s.admit(ctx, ws, ch, nil)
}

func (s *Server) createArchiveResources(ctx context.Context, app *shpyrdv1.App, op *projectArchiveOperation, m *projectArchiveMetadata) error {
	for _, v := range m.Volumes {
		current := &shpyrdv1.Volume{}
		err := s.apps.Get(ctx, types.NamespacedName{Namespace: app.Namespace, Name: v.Name}, current)
		if err == nil {
			continue
		}
		if !apierrors.IsNotFound(err) {
			return err
		}
		op.CreatedVolumes = append(op.CreatedVolumes, v.Name)
		if err := s.saveProjectArchive(ctx, app.Namespace, op); err != nil {
			return err
		}
		current = &shpyrdv1.Volume{ObjectMeta: metav1.ObjectMeta{Name: v.Name, Namespace: app.Namespace, Labels: map[string]string{projectOperationLabel: op.ID}}, Spec: v.Spec}
		current.Spec.FromSnapshot = ""
		current.Spec.StorageClass = ""
		// On the profile's class, as a new disk: the volume keeps the size
		// it asked for, and the provider minimum applies to the disk
		// (RFC-0060, shpyrd-cloud#70).
		if err := s.apps.Create(ctx, current); err != nil {
			return err
		}
	}
	for _, pg := range m.Databases {
		current := &shpyrdv1.Postgres{}
		err := s.apps.Get(ctx, types.NamespacedName{Namespace: app.Namespace, Name: pg.Name}, current)
		if err == nil {
			continue
		}
		if !apierrors.IsNotFound(err) {
			return err
		}
		op.CreatedDatabases = append(op.CreatedDatabases, pg.Name)
		if err := s.saveProjectArchive(ctx, app.Namespace, op); err != nil {
			return err
		}
		current = &shpyrdv1.Postgres{ObjectMeta: metav1.ObjectMeta{Name: pg.Name, Namespace: app.Namespace, Labels: map[string]string{projectOperationLabel: op.ID}, Annotations: map[string]string{shpyrdv1.AnnotationMaintenance: op.ID}}, Spec: pg.Spec}
		current.Spec.Recovery = nil
		if err := s.apps.Create(ctx, current); err != nil {
			return err
		}
	}
	for _, b := range m.Buckets {
		current := &shpyrdv1.ObjectBucket{}
		err := s.apps.Get(ctx, types.NamespacedName{Namespace: app.Namespace, Name: b.Name}, current)
		if err == nil {
			continue
		}
		if !apierrors.IsNotFound(err) {
			return err
		}
		alias := s.archiveAlias(app, b)
		if alias != "" {
			if alias = m.aliases[alias]; alias == "" {
				return errArchiveBucket(b.Name)
			}
		}
		op.CreatedBuckets = append(op.CreatedBuckets, b.Name)
		if err := s.saveProjectArchive(ctx, app.Namespace, op); err != nil {
			return err
		}
		current = &shpyrdv1.ObjectBucket{ObjectMeta: metav1.ObjectMeta{Name: b.Name, Namespace: app.Namespace, Labels: map[string]string{projectOperationLabel: op.ID, shpyrdv1.LabelManagedBy: "shpyrd", shpyrdv1.LabelProject: app.Spec.Slug}}, Spec: b.Spec}
		// The objects live under the name the first project gave them:
		// a restore into another namespace on the gateway serves them
		// through an alias (storage plan step 5), one vetArchiveBuckets
		// accepted. Carried files are written into the bucket's own name
		// instead.
		current.Spec.Alias, current.Spec.SecretName = alias, ""
		if err := s.apps.Create(ctx, current); err != nil {
			return err
		}
		if current.Spec.Alias == "" && !b.Files {
			op.warn(bucketReferenceNote(b.Name))
		}
	}
	return nil
}

func (s *Server) archiveParticipants(app *shpyrdv1.App, op *projectArchiveOperation, m *projectArchiveMetadata, b *projectarchive.Bundle) []projectarchive.Participant {
	var resources []projectarchive.Participant
	for _, v := range m.Volumes {
		invoke := func(ctx context.Context, action string, r io.Reader) error {
			volume := &shpyrdv1.Volume{ObjectMeta: metav1.ObjectMeta{Name: v.Name, Namespace: app.Namespace}, Spec: v.Spec}
			cmd, err := s.archiveVolumeHelper(ctx, app, volume, op.ID, op.warn)
			if err != nil {
				return err
			}
			return cmd(ctx, []string{"/shpyrd-server", "project-volume", action, "/data", op.ID}, r, io.Discard)
		}
		resources = append(resources, projectarchive.Participant{Name: "volume/" + v.Name,
			Stage: func(ctx context.Context) error {
				if b == nil {
					return errors.New("no uploaded archive available")
				}
				f, err := b.Open("volumes/" + v.Name + ".tar")
				if err != nil {
					return err
				}
				defer f.Close()
				return invoke(ctx, "stage", f)
			},
			Commit: func(ctx context.Context) error { return invoke(ctx, "commit", nil) }, Rollback: func(ctx context.Context) error { return invoke(ctx, "rollback", nil) }, Finish: func(ctx context.Context) error { return invoke(ctx, "finish", nil) }})
	}
	for _, pg := range m.Databases {
		if !pg.carried() {
			op.warn(sharedArchiveNote(pg.Name))
			continue
		}
		withDB := func(ctx context.Context, fn func(projectarchive.PostgreSQL) error) error {
			db, err := s.archiveDatabase(ctx, app.Namespace, pg.Name)
			if err != nil {
				return err
			}
			return fn(db)
		}
		resources = append(resources, projectarchive.Participant{Name: "postgres/" + pg.Name,
			Stage: func(ctx context.Context) error {
				if b == nil {
					return errors.New("no uploaded archive available")
				}
				f, err := b.Open("databases/" + pg.Name + ".dump")
				if err != nil {
					return err
				}
				defer f.Close()
				return withDB(ctx, func(db projectarchive.PostgreSQL) error { return db.Stage(ctx, op.ID, f) })
			},
			Commit: func(ctx context.Context) error {
				return withDB(ctx, func(db projectarchive.PostgreSQL) error { return db.Commit(ctx, op.ID) })
			}, Rollback: func(ctx context.Context) error {
				return withDB(ctx, func(db projectarchive.PostgreSQL) error { return db.Rollback(ctx, op.ID) })
			}, Finish: func(ctx context.Context) error {
				return withDB(ctx, func(db projectarchive.PostgreSQL) error { return db.Finish(ctx, op.ID) })
			}})
	}
	return resources
}

// bucketParticipants put the objects an archive carries into the
// project's buckets once the buckets are ready (storage plan step 5).
// Objects have no staging: what is written stays, so a rollback leaves
// them and the report says so; a bucket the restore made goes with the
// rollback.
func (s *Server) bucketParticipants(app *shpyrdv1.App, op *projectArchiveOperation, m *projectArchiveMetadata, b *projectarchive.Bundle) []projectarchive.Participant {
	var resources []projectarchive.Participant
	for _, bucket := range m.Buckets {
		if !bucket.Files {
			continue
		}
		resources = append(resources, projectarchive.Participant{Name: "bucket/" + bucket.Name,
			Stage: func(ctx context.Context) error {
				if b == nil {
					return errors.New("no uploaded archive available")
				}
				f, err := b.Open("buckets/" + bucket.Name + ".tar")
				if err != nil {
					return err
				}
				defer f.Close()
				client, err := s.archiveBucketClient(ctx, app.Namespace, bucket.Name, 5*time.Minute)
				if err != nil {
					return err
				}
				return restoreBucketObjects(ctx, client, f)
			},
			Commit: func(context.Context) error { return nil },
			Rollback: func(context.Context) error {
				op.warn(fmt.Sprintf("bucket %s: the files the archive carried were written before the rollback and stay", bucket.Name))
				return nil
			},
			Finish: func(context.Context) error { return nil }})
	}
	return resources
}

func (s *Server) importArchiveAssets(ctx context.Context, app *shpyrdv1.App, op *projectArchiveOperation, b *projectarchive.Bundle, m *projectArchiveMetadata) error {
	if len(m.Images) > 0 {
		ws, err := s.store.Workspace(ctx, s.workspaceOfApp(ctx, app))
		if err != nil {
			return err
		}
		repo := s.vars(install.VarRegistryHost) + "/apps/" + ids.Short(ws.ID) + "/" + app.Name
		destination, _, err := s.archiveRepository(ctx, repo+"@sha256:"+strings.Repeat("0", 64))
		if err != nil {
			return err
		}
		for original, d := range m.Images {
			if err := b.ImportImage(ctx, destination, d); err != nil {
				return err
			}
			if err := destination.Tag(ctx, d, "restore-"+op.ID+"-"+d.Digest.Encoded()[:12]); err != nil {
				return err
			}
			if m.Status.Image == original {
				m.Status.Image = repo + "@" + d.Digest.String()
			}
		}
	}
	if m.SourceEntry != "" {
		if s.sources == nil {
			return errors.New("source storage is not configured")
		}
		f, err := b.Open(m.SourceEntry)
		if err != nil {
			return err
		}
		source, err := s.sources.PutContext(ctx, f)
		f.Close()
		if err != nil {
			return err
		}
		subpath := ""
		if m.Spec.Source != nil {
			subpath = m.Spec.Source.SubPath
		}
		m.Spec.Source = &shpyrdv1.Source{SubPath: subpath, Blob: &shpyrdv1.BlobSource{URL: source.URL, SHA256: source.SHA256, Ref: "restored archive"}}
	}
	return nil
}

// archiveGitHubAccess runs the GitHub access check for an archive whose
// source is a git repository other than the project's. linked is what the
// restored App records of who linked it: nil leaves the record as it is
// (the same repository), "" removes it (no GitHub repository, or none
// checked).
func (s *Server) archiveGitHubAccess(c *gin.Context, app *shpyrdv1.App, m *projectArchiveMetadata) (*string, bool) {
	src := m.Spec.Source
	if m.SourceEntry != "" || src == nil || src.Git == nil || src.Git.URL == "" {
		none := ""
		return &none, true
	}
	if cur := app.Spec.Source; cur != nil && cur.Git != nil && cur.Git.URL != "" && sameRepository(cur.Git.URL, src.Git.URL) {
		return nil, true
	}
	login, ok := s.githubAccess(c, src.Git.URL)
	return &login, ok
}

func (s *Server) applyArchiveConfiguration(ctx context.Context, app *shpyrdv1.App, m *projectArchiveMetadata, portable bool, linked *string) error {
	current := &shpyrdv1.App{}
	if err := s.apps.Get(ctx, client.ObjectKeyFromObject(app), current); err != nil {
		return err
	}
	spec := *m.Spec.DeepCopy()
	// Recovery must restart the exact old deployment, even when its Git
	// branch moved while the operation was in progress.
	if m.Status.Image != "" {
		setSpecImage(&spec, m.Status.Image)
	}
	spec.ID = current.Spec.ID
	spec.Slug = current.Spec.Slug
	// Routing and access grants belong to the authenticated destination.
	spec.Domains = current.Spec.Domains
	spec.RedirectTo = current.Spec.RedirectTo
	spec.Allow = current.Spec.Allow
	spec.Access = current.Spec.Access
	config := map[string][]byte{}
	if portable {
		for k, v := range m.Globals {
			config[k] = v
		}
		spec.Globals = &shpyrdv1.Globals{Disabled: true}
		setSpecImage(&spec, m.Status.Image)
	}
	// The image the App is left with is judged in both modes: a restored
	// project runs images of its own repositories only; a recovery may also
	// bring back an image of the shared repositories or of another host.
	if refusal := s.vetImage(ctx, current, spec.Image, portable); refusal != nil {
		return refusal
	}
	for k, v := range m.Config {
		config[k] = v
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: current.EnvSecretName(), Namespace: current.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, s.apps, secret, func() error {
		secret.Data = config
		secret.Type = corev1.SecretTypeOpaque
		secret.Labels = map[string]string{shpyrdv1.LabelApp: current.Name}
		return nil
	}); err != nil {
		return err
	}
	current.Spec = spec
	if linked != nil {
		markGitHubLinkedBy(current, *linked)
	}
	if portable {
		release := 0
		if len(m.Status.Releases) > 0 {
			release = m.Status.Releases[len(m.Status.Releases)-1].Number
		}
		current.Annotations[shpyrdv1.AnnotationReleaseNote] = fmt.Sprintf("Restore %s archive (v%d)", m.Name, release)
	}
	return s.apps.Update(ctx, current)
}

func (s *Server) runProjectRestore(ctx context.Context, app *shpyrdv1.App, op *projectArchiveOperation, b *projectarchive.Bundle, m *projectArchiveMetadata, linked *string) error {
	if err := s.importArchiveAssets(ctx, app, op, b, m); err != nil {
		return err
	}
	if err := s.drainProjectArchive(ctx, app, op, true); err != nil {
		return err
	}
	if err := s.createArchiveResources(ctx, app, op, m); err != nil {
		return err
	}
	if err := s.fenceArchiveDatabases(ctx, app, op, m.Databases); err != nil {
		return err
	}
	resources := append(s.archiveParticipants(app, op, m, b), s.bucketParticipants(app, op, m, b)...)
	save := func(c context.Context, state projectarchive.TransactionState) error {
		op.State = state
		return s.saveProjectArchive(c, app.Namespace, op)
	}
	if err := projectarchive.RestoreTransaction(ctx, resources, save); err != nil {
		return err
	}
	if err := s.applyArchiveConfiguration(ctx, app, m, true, linked); err != nil {
		return err
	}
	if err := s.resumeProjectArchive(ctx, app, op); err != nil {
		return err
	}
	if err := projectarchive.FinalizeTransaction(ctx, resources, save); err != nil {
		return err
	}
	if err := s.cleanupArchiveHelpers(ctx, app.Namespace, op.ID); err != nil {
		return err
	}
	return s.clearProjectArchive(ctx, app.Namespace, op)
}

func (s *Server) rollbackProjectArchive(ctx context.Context, app *shpyrdv1.App, op *projectArchiveOperation) error {
	if !op.canRollback() {
		return errors.New("workloads may have resumed; automatic rollback could discard new writes")
	}
	if op.State.Phase == "preparing" {
		if err := s.resumeProjectArchive(ctx, app, op); err != nil {
			return err
		}
		return s.clearProjectArchive(ctx, app.Namespace, op)
	}
	if err := s.drainProjectArchive(ctx, app, op, true); err != nil {
		return err
	}
	resources := s.archiveParticipants(app, op, &op.Original, nil)
	save := func(c context.Context, state projectarchive.TransactionState) error {
		op.State = state
		return s.saveProjectArchive(c, app.Namespace, op)
	}
	if err := projectarchive.RollbackTransaction(ctx, resources, save); err != nil {
		return err
	}
	if err := s.applyArchiveConfiguration(ctx, app, &op.Original, false, nil); err != nil {
		return err
	}
	if err := s.removeCreatedArchiveResources(ctx, app, op); err != nil {
		return err
	}
	if err := s.resumeProjectArchive(ctx, app, op); err != nil {
		return err
	}
	if err := projectarchive.FinalizeTransaction(ctx, resources, save); err != nil {
		return err
	}
	if err := s.cleanupArchiveHelpers(ctx, app.Namespace, op.ID); err != nil {
		return err
	}
	return s.clearProjectArchive(ctx, app.Namespace, op)
}

func (s *Server) removeCreatedArchiveResources(ctx context.Context, app *shpyrdv1.App, op *projectArchiveOperation) error {
	for _, name := range op.CreatedVolumes {
		v := &shpyrdv1.Volume{}
		if err := s.apps.Get(ctx, types.NamespacedName{Namespace: app.Namespace, Name: name}, v); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return err
		}
		if v.Labels[projectOperationLabel] != op.ID {
			return fmt.Errorf("volume %s is no longer owned by this restore", name)
		}
		if err := s.apps.Delete(ctx, v); err != nil {
			return err
		}
	}
	for _, name := range op.CreatedDatabases {
		pg := &shpyrdv1.Postgres{}
		if err := s.apps.Get(ctx, types.NamespacedName{Namespace: app.Namespace, Name: name}, pg); apierrors.IsNotFound(err) {
			delete(op.Limits, name)
			continue
		} else if err != nil {
			return err
		}
		if pg.Labels[projectOperationLabel] != op.ID {
			return fmt.Errorf("database %s is no longer owned by this restore", name)
		}
		if err := s.apps.Delete(ctx, pg); err != nil {
			return err
		}
		delete(op.Limits, name)
	}
	// A bucket the restore made goes, but never the objects under it: they
	// may be another project's, served through an alias, or what was
	// there before the restore. Retain first, then delete.
	for _, name := range op.CreatedBuckets {
		b := &shpyrdv1.ObjectBucket{}
		if err := s.apps.Get(ctx, types.NamespacedName{Namespace: app.Namespace, Name: name}, b); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return err
		}
		if b.Labels[projectOperationLabel] != op.ID {
			return fmt.Errorf("bucket %s is no longer owned by this restore", name)
		}
		if b.Spec.DeletionPolicy != "Retain" {
			before := b.DeepCopy()
			b.Spec.DeletionPolicy = "Retain"
			if err := s.apps.Patch(ctx, b, client.MergeFrom(before)); err != nil {
				return err
			}
		}
		if err := s.apps.Delete(ctx, b); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	// Recovery after workload startup finalizes only resources that still
	// exist. These newly created resources were removed during rollback.
	op.CreatedVolumes = nil
	op.CreatedDatabases = nil
	op.CreatedBuckets = nil
	return s.saveProjectArchive(ctx, app.Namespace, op)
}

// restoredVolumeSize is what a restored volume's disk becomes, for the
// ceiling: rounded to the provider minimum unless it is a shared folder (a
// file system, which has no minimum and ignores the size). The volume
// itself keeps the size it asks for.
func (s *Server) restoredVolumeSize(spec shpyrdv1.VolumeSpec) resource.Quantity {
	if spec.AccessMode == corev1.ReadWriteMany {
		return spec.Size
	}
	size, _ := s.applyVolumeMinimum(spec.Size)
	return size
}
