package sql

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-gorp/gorp/v3"
	"github.com/semaphoreui/semaphore/db"
	"github.com/semaphoreui/semaphore/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTemplateTestProject creates the project + repository a template needs to
// satisfy its foreign keys, and returns the repository id to attach templates to.
func newTemplateTestProject(t *testing.T, store *SqlDb) (projectID int, repositoryID int) {
	t.Helper()

	project, err := store.CreateProject(db.Project{Name: "proj"})
	require.NoError(t, err)

	key, err := store.CreateAccessKey(db.AccessKey{
		ProjectID: &project.ID,
		Type:      db.AccessKeyNone,
	})
	require.NoError(t, err)

	repo, err := store.CreateRepository(db.Repository{
		ProjectID: project.ID,
		Name:      "repo",
		GitURL:    "https://example.com/repo.git",
		GitBranch: "main",
		SSHKeyID:  key.ID,
	})
	require.NoError(t, err)

	return project.ID, repo.ID
}

type templateEnvironmentReads struct {
	count      int
	afterQuery func(int)
}

func (n *templateEnvironmentReads) Printf(format string, args ...any) {
	if strings.Contains(strings.ToLower(fmt.Sprintf(format, args...)), "from project__template_environment ") {
		n.count++
		if n.afterQuery != nil {
			n.afterQuery(n.count)
		}
	}
}

func TestTemplateEnvironmentSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memberships.db")
	reader, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reader.Close()) })
	_, err = reader.Exec(`
		pragma journal_mode=WAL;
		create table project__template_environment (project_id integer, template_id integer, environment_id integer);
		insert into project__template_environment values (1,999,9), (1,999,7), (1,1,8), (2,1,20)`)
	require.NoError(t, err)
	writer, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, writer.Close()) })

	store := CreateDb(util.DbDriverSQLite)
	store.connection.sql = &gorp.DbMap{Db: reader, Dialect: gorp.SqliteDialect{}}
	ids := make([]int, 1001)
	for i := range ids {
		ids[i] = len(ids) - i
	}
	ids[500] = 999
	reads := templateEnvironmentReads{afterQuery: func(n int) {
		if n == 2 {
			_, err := writer.Exec("update project__template_environment set environment_id=environment_id+10 where project_id=1")
			require.NoError(t, err)
		}
	}}
	store.Sql().TraceOn("", &reads)
	groups, n, err := store.getTemplateEnvironmentsByID(1, ids)
	store.Sql().TraceOff()
	require.NoError(t, err)
	require.Equal(t, len(ids), n)
	assert.Equal(t, 3, reads.count)
	assert.Equal(t, []int{7, 9}, groups[999].ids)
	assert.Empty(t, groups[2].ids)
	assert.Equal(t, []int{8}, groups[1].ids)
	updated, _, err := store.getTemplateEnvironmentsByID(1, []int{999, 1})
	require.NoError(t, err)
	assert.Equal(t, []int{17, 19}, updated[999].ids)
	assert.Equal(t, []int{18}, updated[1].ids)
}

func TestTemplateEnvironmentStatementError(t *testing.T) {
	old := util.Config
	t.Cleanup(func() { util.Config = old })
	store := InitConfigCreateTestStore()
	t.Cleanup(store.Close)
	projectID, repositoryID := newTemplateTestProject(t, store)
	env, err := store.CreateEnvironment(db.Environment{ProjectID: projectID, Name: "env", JSON: "{}"})
	require.NoError(t, err)
	var badID int
	for i := 503; i >= 0; i-- {
		tpl, err := store.CreateTemplate(db.Template{
			ProjectID: projectID, RepositoryID: repositoryID, Name: fmt.Sprintf("%03d", i),
			Playbook: "play.yml", EnvironmentIDs: []int{env.ID},
		})
		require.NoError(t, err)
		if i == 502 {
			badID = tpl.ID
		}
	}
	_, err = store.exec(fmt.Sprintf(`create temp view project__template_environment as
		select project_id, template_id,
			case when template_id=%d then abs(-9223372036854775808) else environment_id end as environment_id
		from main.project__template_environment`, badID))
	require.NoError(t, err)
	var reads templateEnvironmentReads
	store.Sql().TraceOn("", &reads)
	partial, err := store.GetTemplatesWithPermissions(projectID, 0, db.TemplateFilter{}, db.RetrieveQueryParams{})
	store.Sql().TraceOff()
	require.ErrorContains(t, err, "integer overflow")
	assert.LessOrEqual(t, reads.count, 4)
	assert.Zero(t, store.Sql().Db.Stats().InUse)
	require.Len(t, partial, 502)
	assert.Equal(t, "501", partial[501].Name)
	assert.Equal(t, []int{env.ID}, partial[501].EnvironmentIDs)
	list, err := store.GetTemplates(projectID, db.TemplateFilter{}, db.RetrieveQueryParams{})
	require.ErrorContains(t, err, "integer overflow")
	assert.Nil(t, list)
}

func TestTemplateEnvironmentBatches(t *testing.T) {
	old := util.Config
	t.Cleanup(func() { util.Config = old })
	store := InitConfigCreateTestStore()
	t.Cleanup(store.Close)
	projectID, repositoryID := newTemplateTestProject(t, store)
	first, err := store.CreateEnvironment(db.Environment{ProjectID: projectID, Name: "first", JSON: "{}"})
	require.NoError(t, err)
	last, err := store.CreateEnvironment(db.Environment{ProjectID: projectID, Name: "last", JSON: "{}"})
	require.NoError(t, err)

	create := func(name string, ids ...int) db.Template {
		t.Helper()
		tpl, err := store.CreateTemplate(db.Template{
			ProjectID: projectID, RepositoryID: repositoryID, Name: name, Playbook: "play.yml", EnvironmentIDs: ids,
		})
		require.NoError(t, err)
		return tpl
	}
	both := create("c", last.ID, first.ID, last.ID)
	one := create("b", last.ID)
	empty := create("a")
	other, err := store.CreateProject(db.Project{Name: "other"})
	require.NoError(t, err)
	_, err = store.exec("insert into project__template_environment (project_id, template_id, environment_id) values (?, ?, ?)",
		other.ID, empty.ID, first.ID)
	require.NoError(t, err)

	var reads templateEnvironmentReads
	store.Sql().TraceOn("", &reads)
	list, err := store.GetTemplatesWithPermissions(projectID, 0, db.TemplateFilter{}, db.RetrieveQueryParams{})
	store.Sql().TraceOff()
	require.NoError(t, err)
	require.Len(t, list, 3)
	assert.Equal(t, 1, reads.count)
	assert.Equal(t, []int{empty.ID, one.ID, both.ID}, []int{list[0].ID, list[1].ID, list[2].ID})
	assert.Equal(t, []int{}, list[0].EnvironmentIDs)
	assert.Zero(t, list[0].EnvironmentID)
	assert.Equal(t, []int{last.ID}, list[1].EnvironmentIDs)
	assert.Equal(t, []int{first.ID, last.ID}, list[2].EnvironmentIDs)
	assert.Equal(t, first.ID, list[2].EnvironmentID)

	// Simulate a malformed junction row without changing the fixture's constraints.
	_, err = store.exec("create temp table project__template_environment as select * from main.project__template_environment")
	require.NoError(t, err)
	_, err = store.exec("update project__template_environment set environment_id='bad' where template_id=?", one.ID)
	require.NoError(t, err)
	partial, err := store.GetTemplatesWithPermissions(projectID, 0, db.TemplateFilter{}, db.RetrieveQueryParams{})
	require.ErrorContains(t, err, "environment_id")
	assert.Equal(t, list[:1], partial)

	// A later statement failure must not hide the earlier conversion error
	// or discard the templates that precede it in list order.
	_, err = store.exec(fmt.Sprintf(`alter table temp.project__template_environment rename to memberships;
		create temp view project__template_environment as
		select project_id, template_id,
			case when template_id=%d then abs(-9223372036854775808) else environment_id end as environment_id
		from memberships`, both.ID))
	require.NoError(t, err)
	_, err = store.GetTemplateEnvironments(projectID, both.ID)
	require.ErrorContains(t, err, "integer overflow")
	partial, err = store.GetTemplatesWithPermissions(projectID, 0, db.TemplateFilter{}, db.RetrieveQueryParams{})
	require.ErrorContains(t, err, "environment_id")
	assert.Equal(t, list[:1], partial)
}

func TestCreateTemplateReturnsPersistedVaultIDs(t *testing.T) {
	store := InitConfigCreateTestStore()
	projectID, repositoryID := newTemplateTestProject(t, store)

	script := "vault-client.py"
	created, err := store.CreateTemplate(db.Template{
		ProjectID:    projectID,
		RepositoryID: repositoryID,
		Name:         "with-vault",
		Playbook:     "site.yml",
		Vaults: []db.TemplateVault{
			{
				Type:   db.TemplateVaultScript,
				Script: &script,
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, created.Vaults, 1)
	assert.NotZero(t, created.Vaults[0].ID)
	assert.Equal(t, projectID, created.Vaults[0].ProjectID)
	assert.Equal(t, created.ID, created.Vaults[0].TemplateID)
}

// TestTemplateExecutorImageRoundTrip checks project__template.executor_image is
// written, read back, updated and cleared through the store.
func TestTemplateExecutorImageRoundTrip(t *testing.T) {
	store := InitConfigCreateTestStore()
	projectID, repositoryID := newTemplateTestProject(t, store)

	image := "my-registry/job:1.2"
	created, err := store.CreateTemplate(db.Template{
		ProjectID:     projectID,
		RepositoryID:  repositoryID,
		Name:          "with-image",
		Playbook:      "site.yml",
		ExecutorImage: &image,
	})
	require.NoError(t, err)

	loaded, err := store.GetTemplate(projectID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, image, *loaded.ExecutorImage)

	// getTemplates() builds its own column list, so it needs asserting separately.
	listed, err := store.GetTemplates(projectID, db.TemplateFilter{}, db.RetrieveQueryParams{})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, image, *listed[0].ExecutorImage)

	newImage := "my-registry/job:2.0"
	loaded.ExecutorImage = &newImage
	require.NoError(t, store.UpdateTemplate(loaded))

	loaded, err = store.GetTemplate(projectID, created.ID)
	require.NoError(t, err)
	assert.Equal(t, newImage, *loaded.NormalizedExecutorImage())

	// Clearing the field in the WebUI sends "", which must be stored as NULL.
	blank := ""
	loaded.ExecutorImage = &blank
	require.NoError(t, store.UpdateTemplate(loaded))

	loaded, err = store.GetTemplate(projectID, created.ID)
	require.NoError(t, err)
	assert.Nil(t, loaded.NormalizedExecutorImage())
	assert.Empty(t, loaded.ExecutorImage)
}

// TestTemplateWithoutExecutorImage guards the common case: a template that does
// not override the image reads back as nil rather than failing to scan NULL.
func TestTemplateWithoutExecutorImage(t *testing.T) {
	store := InitConfigCreateTestStore()
	projectID, repositoryID := newTemplateTestProject(t, store)

	created, err := store.CreateTemplate(db.Template{
		ProjectID:    projectID,
		RepositoryID: repositoryID,
		Name:         "no-image",
		Playbook:     "site.yml",
	})
	require.NoError(t, err)

	loaded, err := store.GetTemplate(projectID, created.ID)
	require.NoError(t, err)
	assert.Nil(t, loaded.ExecutorImage)
}

// TestTemplateNameUniqueness covers the check which lets a template be referred
// to by name: a name may be reused across projects, but not inside one.
func TestTemplateNameUniqueness(t *testing.T) {
	store := InitConfigCreateTestStore()
	projectID, repositoryID := newTemplateTestProject(t, store)

	newTemplate := func(name string) db.Template {
		return db.Template{
			ProjectID:    projectID,
			RepositoryID: repositoryID,
			Name:         name,
			Playbook:     "site.yml",
		}
	}

	build, err := store.CreateTemplate(newTemplate("Build website"))
	require.NoError(t, err)

	t.Run("a duplicate name is rejected", func(t *testing.T) {
		_, err := store.CreateTemplate(newTemplate("Build website"))

		require.Error(t, err)
		assert.ErrorContains(t, err, "already exists")
	})

	t.Run("a free name is accepted", func(t *testing.T) {
		_, err := store.CreateTemplate(newTemplate("Deploy website"))

		assert.NoError(t, err)
	})

	t.Run("the same name in another project is accepted", func(t *testing.T) {
		otherProjectID, otherRepositoryID := newTemplateTestProject(t, store)

		_, err := store.CreateTemplate(db.Template{
			ProjectID:    otherProjectID,
			RepositoryID: otherRepositoryID,
			Name:         "Build website",
			Playbook:     "site.yml",
		})

		assert.NoError(t, err)
	})

	t.Run("a template keeps its own name on update", func(t *testing.T) {
		description := "edited"
		build.Description = &description

		assert.NoError(t, store.UpdateTemplate(build))
	})

	t.Run("renaming onto another template is rejected", func(t *testing.T) {
		renamed := build
		renamed.Name = "Deploy website"

		err := store.UpdateTemplate(renamed)

		require.Error(t, err)
		assert.ErrorContains(t, err, "already exists")
	})
}

// TestTemplate_WorkingDirectoryRoundTrip checks
// project__template.working_directory is written, read back, updated, and
// cleared through the store.
func TestTemplate_WorkingDirectoryRoundTrip(t *testing.T) {
	store := InitConfigCreateTestStore()
	projectID, repositoryID := newTemplateTestProject(t, store)

	inventory, err := store.CreateInventory(db.Inventory{
		ProjectID: projectID,
		Name:      "inventory",
		Type:      db.InventoryStatic,
	})
	require.NoError(t, err)

	wd := "deploy/ansible"
	created, err := store.CreateTemplate(db.Template{
		ProjectID:        projectID,
		InventoryID:      &inventory.ID,
		RepositoryID:     repositoryID,
		Name:             "with-working-directory",
		Playbook:         "site.yml",
		WorkingDirectory: &wd,
		App:              db.AppAnsible,
	})
	require.NoError(t, err)

	loaded, err := store.GetTemplate(projectID, created.ID)
	require.NoError(t, err)
	require.NotNil(t, loaded.WorkingDirectory)
	assert.Equal(t, "deploy/ansible", *loaded.WorkingDirectory)

	listed, err := store.GetTemplates(projectID, db.TemplateFilter{}, db.RetrieveQueryParams{})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.NotNil(t, listed[0].WorkingDirectory)
	assert.Equal(t, "deploy/ansible", *listed[0].WorkingDirectory)

	*loaded.WorkingDirectory = "deploy/production"
	require.NoError(t, store.UpdateTemplate(loaded))

	loaded, err = store.GetTemplate(projectID, created.ID)
	require.NoError(t, err)
	require.NotNil(t, loaded.WorkingDirectory)
	assert.Equal(t, "deploy/production", *loaded.WorkingDirectory)

	loaded.WorkingDirectory = nil
	require.NoError(t, store.UpdateTemplate(loaded))

	loaded, err = store.GetTemplate(projectID, created.ID)
	require.NoError(t, err)
	assert.Nil(t, loaded.WorkingDirectory)
}

// TestTemplateSuppressAlertsRoundTrip checks both suppress_*_alerts flags are
// written, returned by GetTemplate and GetTemplates (own column list), and
// updated independently.
func TestTemplateSuppressAlertsRoundTrip(t *testing.T) {
	store := InitConfigCreateTestStore()
	projectID, repositoryID := newTemplateTestProject(t, store)

	created, err := store.CreateTemplate(db.Template{
		ProjectID:             projectID,
		RepositoryID:          repositoryID,
		Name:                  "suppress-alerts",
		Playbook:              "site.yml",
		SuppressSuccessAlerts: true,
		SuppressErrorAlerts:   true,
	})
	require.NoError(t, err)
	assert.True(t, created.SuppressSuccessAlerts)
	assert.True(t, created.SuppressErrorAlerts)

	loaded, err := store.GetTemplate(projectID, created.ID)
	require.NoError(t, err)
	assert.True(t, loaded.SuppressSuccessAlerts)
	assert.True(t, loaded.SuppressErrorAlerts)

	listed, err := store.GetTemplates(projectID, db.TemplateFilter{}, db.RetrieveQueryParams{})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.True(t, listed[0].SuppressSuccessAlerts)
	assert.True(t, listed[0].SuppressErrorAlerts)

	loaded.SuppressErrorAlerts = false
	require.NoError(t, store.UpdateTemplate(loaded))

	loaded, err = store.GetTemplate(projectID, created.ID)
	require.NoError(t, err)
	assert.True(t, loaded.SuppressSuccessAlerts)
	assert.False(t, loaded.SuppressErrorAlerts)
}
