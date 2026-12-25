package server

/*
TestDeltaScope — GET /api/w/sync answers with what the list routes show the caller, role by role.

One company has an owner, an admin, a manager, an employee on the members-only project, an
employee on no project and a customer; a second company runs next door. The same fixtures go in
front of every caller and each delta is checked against what that caller may open:

	owner, admin, manager   everything in their workspace, tombstones included
	employee on a project   the workspace-visible projects and the ones they are on
	employee on no project  the workspace-visible projects; a task assigned to them brings its
	                        project, that one task and its comments, nothing else of the project
	customer                the projects of their client (or the ones they were added to) and
	                        what is inside them
	company two             no row of company one, and company one none of theirs

The issue list and the issue itself answer by the same rule as the delta.

TestProjectLimitedScope — a caller limited to one project (Scope.ProjectIDs, the way an MCP token
narrows its owner) reads that project and nothing else, through the service the REST routes and
the MCP tools share and through the MCP tools themselves, while the same caller without the limit
still reads everything. A customer and a member held to one project by a token read that project's
rows through the delta and the issue list, and nothing of the other project.

	TEST_DATABASE_URL=… TEST_APP_DATABASE_URL=… go test -count=1 ./internal/server/ -run 'DeltaScope|ProjectLimitedScope' -v
*/

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fadymondy/mahaam/internal/reports"
	"github.com/fadymondy/mahaam/internal/tenant"
	"github.com/fadymondy/mahaam/internal/work"
)

// deltaRows is the part of a delta these tests read.
type deltaRows struct {
	Projects []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"projects"`
	Tasks []struct {
		ID        string `json:"id"`
		Key       string `json:"key"`
		ProjectID string `json:"project_id"`
		Title     string `json:"title"`
	} `json:"tasks"`
	Issues []struct {
		Key       string  `json:"key"`
		Title     string  `json:"title"`
		ProjectID *string `json:"project_id"`
	} `json:"issues"`
	Comments []struct {
		ID     string `json:"id"`
		TaskID string `json:"task_id"`
		Body   string `json:"body"`
	} `json:"comments"`
	TimeEntries []struct {
		ID          string  `json:"id"`
		ProjectID   *string `json:"project_id"`
		Description string  `json:"description"`
	} `json:"time_entries"`
	Deletions []struct {
		Entity string `json:"entity"`
		ID     string `json:"id"`
	} `json:"deletions"`
}

func deltaOf(t *testing.T, c *client, since string) deltaRows {
	t.Helper()
	path := "/api/w/sync"
	if since != "" {
		path += "?since=" + url.QueryEscape(since)
	}
	code, b := c.do(http.MethodGet, path, nil)
	if code != http.StatusOK {
		t.Fatalf("sync since=%q: %d %s", since, code, b)
	}
	var d deltaRows
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatalf("sync body: %v: %s", err, b)
	}
	return d
}

// carried is every name the delta spells out: project names, task titles, issue titles, comment
// bodies and time entry descriptions. The fixtures give each of them a name of its own.
func (d deltaRows) carried() map[string]bool {
	set := map[string]bool{}
	for _, p := range d.Projects {
		set[p.Name] = true
	}
	for _, x := range d.Tasks {
		set[x.Title] = true
	}
	for _, i := range d.Issues {
		set[i.Title] = true
	}
	for _, c := range d.Comments {
		set[c.Body] = true
	}
	for _, e := range d.TimeEntries {
		set[e.Description] = true
	}
	return set
}

// syncTitles is every name a service-level delta spells out (the same set carried() reads from the HTTP body).
func syncTitles(page *work.SyncPage) map[string]bool {
	set := map[string]bool{}
	for _, p := range page.Projects {
		set[p.Name] = true
	}
	for _, x := range page.Tasks {
		set[x.Title] = true
	}
	for _, i := range page.Issues {
		set[i.Title] = true
	}
	for _, c := range page.Comments {
		set[c.Body] = true
	}
	for _, e := range page.TimeEntries {
		set[e.Description] = true
	}
	return set
}

func (d deltaRows) tombstones(entity string) map[string]bool {
	set := map[string]bool{}
	for _, x := range d.Deletions {
		if x.Entity == entity {
			set[x.ID] = true
		}
	}
	return set
}

// projectsOf counts the projects of this run in the delta (the workspace's Inbox project, which holds
// the issues filed without a project, is not one of them).
func (d deltaRows) projectsOf(tag string) int {
	n := 0
	for _, p := range d.Projects {
		if strings.Contains(p.Name, tag) {
			n++
		}
	}
	return n
}

func (d deltaRows) hasTask(id string) bool {
	for _, x := range d.Tasks {
		if x.ID == id {
			return true
		}
	}
	return false
}

// expectDelta checks one caller's delta: every name in want is there, none in absent is.
func expectDelta(t *testing.T, who string, d deltaRows, want, absent []string) {
	t.Helper()
	set := d.carried()
	for _, w := range want {
		if !set[w] {
			t.Errorf("%s: the delta lacks %q", who, w)
		}
	}
	for _, a := range absent {
		if set[a] {
			t.Errorf("%s: the delta carries %q, outside what this caller may open", who, a)
		}
	}
}

func join(lists ...[]string) []string {
	out := []string{}
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}

// scopeFixture is a project with two tasks, a comment on the first and an issue of its own.
type scopeFixture struct {
	id, name                 string
	taskKey, taskID, task    string
	extraKey, extraID, extra string
	comment, issue, issueKey string
}

func (f scopeFixture) names() []string { return []string{f.name, f.task, f.extra, f.comment, f.issue} }

func TestDeltaScope(t *testing.T) {
	a, srv := bootStack(t)
	tag := rnd()

	owner, _, _ := signup(t, a, srv.URL, "ds-owner")
	adminC, adminID, _ := signup(t, a, srv.URL, "ds-admin")
	mgrC, mgrID, _ := signup(t, a, srv.URL, "ds-manager")
	onB, onBID, _ := signup(t, a, srv.URL, "ds-onb")
	none, noneID, _ := signup(t, a, srv.URL, "ds-none")
	cust, custID, _ := signup(t, a, srv.URL, "ds-cust")
	ws := owner.must("POST", "/api/me/workspaces", map[string]string{"name": "Delta " + tag}, 201)["workspace"].(map[string]any)["id"].(string)
	for c, m := range map[*client][2]string{adminC: {adminID, "admin"}, mgrC: {mgrID, "manager"}, onB: {onBID, "member"}, none: {noneID, "member"}, cust: {custID, "client"}} {
		if _, err := a.SysDB.Exec(`INSERT INTO workspace_members (workspace_id, user_id, role, status) VALUES ($1, $2, $3, 'active')`, ws, m[0], m[1]); err != nil {
			t.Fatal(err)
		}
		c.ws = ws
	}
	owner.ws = ws

	// A project, two tasks, a comment on the first and an issue; workspace-visible or members-only.
	build := func(label, visibility string) scopeFixture {
		f := scopeFixture{name: "P-" + label + "-" + tag, task: "task-" + label + "-" + tag, extra: "extra-" + label + "-" + tag,
			comment: "comment-" + label + "-" + tag, issue: "issue-" + label + "-" + tag}
		f.id = owner.must("POST", "/api/w/projects", map[string]any{"name": f.name, "visibility": visibility}, 201)["id"].(string)
		tk := owner.must("POST", "/api/w/projects/"+f.id+"/tasks", map[string]any{"title": f.task}, 201)
		f.taskKey, f.taskID = tk["key"].(string), tk["id"].(string)
		ex := owner.must("POST", "/api/w/projects/"+f.id+"/tasks", map[string]any{"title": f.extra}, 201)
		f.extraKey, f.extraID = ex["key"].(string), ex["id"].(string)
		owner.must("POST", "/api/w/tasks/"+f.taskKey+"/comments", map[string]any{"body": f.comment}, 201)
		f.issueKey = owner.must("POST", "/api/w/issues", map[string]any{"title": f.issue, "project": f.id}, 201)["key"].(string)
		return f
	}
	open := build("open", "workspace")
	hidden := build("hidden", "members")
	mine := build("client", "workspace") // the customer's project
	other := build("other", "workspace") // another client's project
	loose := "issue-loose-" + tag        // an issue of the workspace itself, no project
	owner.must("POST", "/api/w/issues", map[string]any{"title": loose}, 201)

	// The employee on the members-only project, and the customer on their client's project.
	owner.must("PUT", "/api/w/projects/"+hidden.id+"/members/"+onBID, map[string]any{"role": "member"}, 200)
	mineClient := owner.must("POST", "/api/w/clients", map[string]any{"name": "Client mine " + tag}, 201)["id"].(string)
	otherClient := owner.must("POST", "/api/w/clients", map[string]any{"name": "Client other " + tag}, 201)["id"].(string)
	owner.must("PATCH", "/api/w/projects/"+mine.id, map[string]any{"client_id": mineClient}, 200)
	owner.must("PATCH", "/api/w/projects/"+other.id, map[string]any{"client_id": otherClient}, 200)
	owner.must("PUT", "/api/w/projects/"+mine.id+"/members/"+custID, map[string]any{"role": "member"}, 200)

	// Owner and employee log time: a delta carries a caller's own entries only.
	base := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Minute)
	logTime := func(c *client, project, what string, slot int) {
		start := base.Add(time.Duration(slot) * 20 * time.Minute)
		c.must("POST", "/api/w/time/entries", map[string]any{"project": project, "description": what,
			"started_at": start.Format(time.RFC3339), "ended_at": start.Add(10 * time.Minute).Format(time.RFC3339)}, 201)
	}
	ownerTime, noneTime := "time-owner-"+tag, "time-none-"+tag
	logTime(owner, hidden.id, ownerTime, 0)
	logTime(none, open.id, noneTime, 0)

	// A task only the employee on no project will be given later, and two deletions: one in the
	// members-only project, one in a project everybody sees.
	third, thirdNote := "third-hidden-"+tag, "note-third-"+tag
	thirdKey := owner.must("POST", "/api/w/projects/"+hidden.id+"/tasks", map[string]any{"title": third}, 201)["key"].(string)
	owner.must("POST", "/api/w/tasks/"+thirdKey+"/comments", map[string]any{"body": thirdNote}, 201)
	owner.must("DELETE", "/api/w/tasks/"+hidden.extraKey, nil, 204)
	owner.must("DELETE", "/api/w/tasks/"+open.extraKey, nil, 204)
	gone := []string{hidden.extraID, open.extraID}
	since := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339Nano)

	// What is left of each project once its extra task is gone.
	left := func(f scopeFixture) []string { return []string{f.name, f.task, f.comment, f.issue} }
	everything := join(left(open), left(hidden), []string{third, thirdNote}, mine.names(), other.names(), []string{loose})

	// Company two: its own owner, workspace, project, task and issue.
	owner2, _, _ := signup(t, a, srv.URL, "ds-owner2")
	ws2 := owner2.must("POST", "/api/me/workspaces", map[string]string{"name": "Delta two " + tag}, 201)["workspace"].(map[string]any)["id"].(string)
	owner2.ws = ws2
	p2 := owner2.must("POST", "/api/w/projects", map[string]any{"name": "P-two-" + tag}, 201)["id"].(string)
	owner2.must("POST", "/api/w/projects/"+p2+"/tasks", map[string]any{"title": "task-two-" + tag}, 201)
	owner2.must("POST", "/api/w/issues", map[string]any{"title": "issue-two-" + tag, "project": p2}, 201)
	twoNames := []string{"P-two-" + tag, "task-two-" + tag, "issue-two-" + tag}

	for _, from := range []string{"", since} {
		label := "first sync"
		if from != "" {
			label = "delta"
		}

		// Owner, admin and manager: their whole workspace, and no row of company two.
		for who, c := range map[string]*client{"owner": owner, "admin": adminC, "manager": mgrC} {
			d := deltaOf(t, c, from)
			expectDelta(t, who+" "+label, d, everything, twoNames)
			if n := d.projectsOf(tag); n != 4 {
				t.Errorf("%s %s: %d projects, want 4", who, label, n)
			}
			if from != "" {
				for _, id := range gone {
					if !d.tombstones("tasks")[id] {
						t.Errorf("%s %s: no tombstone for the deleted task %s", who, label, id)
					}
				}
			}
		}
		// The owner's time is the owner's own.
		expectDelta(t, "owner "+label+" time", deltaOf(t, owner, from), []string{ownerTime}, []string{noneTime})

		// The employee on the members-only project: the workspace-visible projects and that one.
		d := deltaOf(t, onB, from)
		expectDelta(t, "employee on a project "+label, d, everything, twoNames)
		if n := d.projectsOf(tag); n != 4 || len(d.Deletions) != 0 {
			t.Errorf("employee on a project %s: %d projects (want 4), tombstones %v", label, n, d.Deletions)
		}

		// The employee on no project: the workspace-visible projects, nothing of the members-only one.
		d = deltaOf(t, none, from)
		expectDelta(t, "employee on no project "+label, d,
			join(left(open), mine.names(), other.names(), []string{loose}),
			join(left(hidden), []string{hidden.extra, third, thirdNote}, twoNames, []string{ownerTime}))
		expectDelta(t, "employee on no project "+label+" time", d, []string{noneTime}, nil)
		if n := d.projectsOf(tag); n != 3 || len(d.Deletions) != 0 {
			t.Errorf("employee on no project %s: %d projects (want 3), tombstones %v", label, n, d.Deletions)
		}

		// The customer: the project of their client and what is inside it.
		d = deltaOf(t, cust, from)
		expectDelta(t, "customer "+label, d, mine.names(),
			join(left(open), left(hidden), []string{third, thirdNote}, other.names(), twoNames, []string{loose, ownerTime, noneTime}))
		if n := d.projectsOf(tag); n != 1 || len(d.Deletions) != 0 {
			t.Errorf("customer %s: %d projects (want 1), tombstones %v", label, n, d.Deletions)
		}

		// Company two: its own rows, none of company one's.
		expectDelta(t, "company two "+label, deltaOf(t, owner2, from), twoNames, everything)
	}

	// The issue list and the issue itself follow the delta.
	for who, c := range map[string]*client{"employee on no project": none, "customer": cust} {
		code, b := c.do(http.MethodGet, "/api/w/issues?include_board=true", nil)
		if code != http.StatusOK {
			t.Fatalf("%s: issue list %d %s", who, code, b)
		}
		if strings.Contains(string(b), hidden.issue) {
			t.Errorf("%s: the issue list carries %q", who, hidden.issue)
		}
		if code, _ := c.do(http.MethodGet, "/api/w/issues/"+hidden.issueKey, nil); code != http.StatusNotFound {
			t.Errorf("%s: opening the issue of the members-only project answers %d, want 404", who, code)
		}
	}
	code, b := cust.do(http.MethodGet, "/api/w/issues?include_board=true", nil)
	if code != http.StatusOK || strings.Contains(string(b), loose) || strings.Contains(string(b), open.issue) || !strings.Contains(string(b), mine.issue) {
		t.Errorf("customer: issue list %d %s", code, b)
	}

	// A task assigned to the employee on no project shows the members-only project, that one task
	// and its comments — not the project's other tasks. (A task is assigned to someone who can see its
	// project; taking them off the project afterwards leaves the assignment, which is what is read here.)
	owner.must("PUT", "/api/w/projects/"+hidden.id+"/members/"+noneID, map[string]any{"role": "member"}, 200)
	owner.must("PUT", "/api/w/tasks/"+hidden.taskKey+"/assignees", map[string]any{"user_ids": []string{noneID}}, 200)
	owner.must("DELETE", "/api/w/projects/"+hidden.id+"/members/"+noneID, nil, 200)
	d := deltaOf(t, none, "")
	expectDelta(t, "employee with an assigned task", d, []string{hidden.name, hidden.task, hidden.comment}, []string{third, thirdNote, hidden.issue})
	if !d.hasTask(hidden.taskID) {
		t.Errorf("employee with an assigned task: task %s is missing", hidden.taskID)
	}

	// The issue tracker follows the same rule: the card they were given and the issue that mirrors it,
	// not the project's other cards or its issues.
	code, b = none.do(http.MethodGet, "/api/w/issues?include_board=true", nil)
	if code != http.StatusOK || !strings.Contains(string(b), hidden.task) || strings.Contains(string(b), third) || strings.Contains(string(b), hidden.issue) {
		t.Errorf("employee with an assigned task: issue list %d %s", code, b)
	}
	if code, _ := none.do(http.MethodGet, "/api/w/issues/"+hidden.issueKey, nil); code != http.StatusNotFound {
		t.Errorf("employee with an assigned task: opening another issue of that project answers %d, want 404", code)
	}
	if code, _ := none.do(http.MethodGet, "/api/w/issues/"+hidden.taskKey, nil); code != http.StatusOK {
		t.Errorf("employee with an assigned task: opening the issue of their own task answers %d, want 200", code)
	}
}

// ---- a caller limited to one project -------------------------------------------------------------

func TestProjectLimitedScope(t *testing.T) {
	a, srv := bootStack(t)
	tag := rnd()

	owner, ownerID, _ := signup(t, a, srv.URL, "pl-owner")
	mia, miaID, _ := signup(t, a, srv.URL, "pl-mia")
	ws := owner.must("POST", "/api/me/workspaces", map[string]string{"name": "Limit " + tag}, 201)["workspace"].(map[string]any)["id"].(string)
	if _, err := a.SysDB.Exec(`INSERT INTO workspace_members (workspace_id, user_id, role, status) VALUES ($1, $2, 'member', 'active')`, ws, miaID); err != nil {
		t.Fatal(err)
	}
	owner.ws, mia.ws = ws, ws

	type fixture struct{ id, name, key, task, comment, issue, extraKey string }
	build := func(label string) fixture {
		f := fixture{name: "P-" + label + "-" + tag, task: "task-" + label + "-" + tag, comment: "comment-" + label + "-" + tag, issue: "issue-" + label + "-" + tag}
		f.id = owner.must("POST", "/api/w/projects", map[string]any{"name": f.name, "billing_mode": "hourly"}, 201)["id"].(string)
		f.key = owner.must("POST", "/api/w/projects/"+f.id+"/tasks", map[string]any{"title": f.task}, 201)["key"].(string)
		f.extraKey = owner.must("POST", "/api/w/projects/"+f.id+"/tasks", map[string]any{"title": "extra-" + label + "-" + tag}, 201)["key"].(string)
		owner.must("POST", "/api/w/tasks/"+f.key+"/comments", map[string]any{"body": f.comment}, 201)
		owner.must("POST", "/api/w/issues", map[string]any{"title": f.issue, "project": f.id}, 201)
		return f
	}
	in, out := build("in"), build("out")
	loose := "issue-loose-" + tag
	owner.must("POST", "/api/w/issues", map[string]any{"title": loose}, 201)

	// A customer who works both projects, to be held to one of them by a token.
	_, custID, _ := signup(t, a, srv.URL, "pl-cust")
	if _, err := a.SysDB.Exec(`INSERT INTO workspace_members (workspace_id, user_id, role, status) VALUES ($1, $2, 'client', 'active')`, ws, custID); err != nil {
		t.Fatal(err)
	}
	for _, f := range []fixture{in, out} {
		owner.must("PUT", "/api/w/projects/"+f.id+"/members/"+custID, map[string]any{"role": "member"}, 200)
	}

	// Time: the owner's and Mia's, in both projects, and the owner's with no project at all.
	base := time.Now().UTC().Add(-6 * time.Hour).Truncate(time.Minute)
	logTime := func(c *client, project, what string, slot int) string {
		start := base.Add(time.Duration(slot) * 20 * time.Minute)
		body := map[string]any{"description": what, "started_at": start.Format(time.RFC3339), "ended_at": start.Add(10 * time.Minute).Format(time.RFC3339)}
		if project != "" {
			body["project"] = project
		}
		return c.must("POST", "/api/w/time/entries", body, 201)["id"].(string)
	}
	logTime(owner, in.id, "time-owner-in-"+tag, 0)
	logTime(owner, out.id, "time-owner-out-"+tag, 1)
	ownerFree := logTime(owner, "", "time-owner-free-"+tag, 2)
	logTime(mia, in.id, "time-mia-in-"+tag, 0)
	miaOut := logTime(mia, out.id, "time-mia-out-"+tag, 1)
	mia.must("POST", "/api/w/time/start", map[string]any{"project": out.id, "description": "timer-mia-out-" + tag}, 201)
	owner.must("DELETE", "/api/w/tasks/"+in.extraKey, nil, 204) // a tombstone for the delta
	since := time.Now().Add(-10 * time.Minute).UTC()

	sv := work.New(a)
	scopeFor := func(userID string, limit []string) context.Context {
		s, err := tenant.Resolve(context.Background(), a.SysDB, userID, ws)
		if err != nil {
			t.Fatal(err)
		}
		s.ProjectIDs = limit
		if len(limit) > 0 {
			s.Via = "mcp"
		}
		return tenant.With(context.Background(), s)
	}
	limited, free := scopeFor(ownerID, []string{in.id}), scopeFor(ownerID, nil)
	// The entries were logged a few hours ago: ask for the day they started on up to today, so a run just
	// after midnight reads them too.
	day, from := time.Now().UTC().Format("2006-01-02"), base.Format("2006-01-02")
	entries := func(ctx context.Context) map[string]bool {
		list, err := sv.ListTimeEntries(ctx, work.EntryFilter{User: "*", From: from, To: day, Limit: 500})
		if err != nil {
			t.Fatal(err)
		}
		set := map[string]bool{}
		for _, e := range list {
			set[e.Description] = true
		}
		return set
	}

	// 1. The delta, first and later.
	for _, from := range []time.Time{{}, since} {
		page, err := sv.Sync(limited, from)
		if err != nil {
			t.Fatal(err)
		}
		set := map[string]bool{}
		for _, p := range page.Projects {
			set[p.Name] = true
		}
		for _, x := range page.Tasks {
			set[x.Title] = true
		}
		for _, i := range page.Issues {
			set[i.Title] = true
		}
		for _, c := range page.Comments {
			set[c.Body] = true
		}
		for _, e := range page.TimeEntries {
			set[e.Description] = true
		}
		for _, w := range []string{in.name, in.task, in.comment, in.issue, "time-owner-in-" + tag} {
			if !set[w] {
				t.Errorf("limited delta lacks %q", w)
			}
		}
		for _, n := range []string{out.name, out.task, out.comment, out.issue, loose, "time-owner-out-" + tag, "time-owner-free-" + tag} {
			if set[n] {
				t.Errorf("limited delta carries %q, outside the project", n)
			}
		}
		if len(page.Deletions) != 0 {
			t.Errorf("limited delta carries tombstones: %v", page.Deletions)
		}
	}
	page, err := sv.Sync(free, since)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, p := range page.Projects {
		seen[p.Name] = true
	}
	for _, i := range page.Issues {
		seen[i.Title] = true
	}
	for _, w := range []string{in.name, out.name, in.issue, out.issue, loose} {
		if !seen[w] {
			t.Errorf("the same caller without the limit lacks %q", w)
		}
	}
	if len(page.Deletions) == 0 {
		t.Error("the same caller without the limit has no tombstone")
	}

	// 2. The feed.
	feed, err := sv.WorkspaceActivity(limited, 200)
	if err != nil {
		t.Fatal(err)
	}
	if len(feed) == 0 {
		t.Error("limited feed is empty: the project's own entries are missing")
	}
	for _, e := range feed {
		if e.ProjectID == nil || *e.ProjectID != in.id {
			t.Errorf("limited feed carries an entry of project %v (%s %s)", e.ProjectID, e.Action, e.SubjectType)
		}
	}
	if all, _ := sv.WorkspaceActivity(free, 200); len(all) <= len(feed) {
		t.Errorf("the same feed without the limit has %d entries, the limited one %d", len(all), len(feed))
	}

	// 3. Tasks and their threads.
	tasks, err := sv.ListTasks(limited, work.TaskFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) == 0 {
		t.Error("limited task list is empty")
	}
	for _, x := range tasks {
		if x.ProjectID != in.id {
			t.Errorf("limited task list carries %s of another project", x.Key)
		}
	}
	if all, _ := sv.ListTasks(free, work.TaskFilter{}); len(all) < 3 {
		t.Errorf("the same task list without the limit: %d tasks, want the projects' all", len(all))
	}
	if _, err := sv.GetTask(limited, out.key); err == nil {
		t.Error("limited caller opened a task of another project")
	}
	if _, err := sv.ListComments(limited, out.key); err == nil {
		t.Error("limited caller read the comments of another project's task")
	}
	if _, err := sv.GetTask(free, out.key); err != nil {
		t.Errorf("the same caller without the limit: %v", err)
	}

	// 4. Other people's time, the way the manage tools ask for it.
	got := entries(limited)
	for _, w := range []string{"time-mia-in-" + tag, "time-owner-in-" + tag} {
		if !got[w] {
			t.Errorf("limited time list lacks %q: %v", w, got)
		}
	}
	for _, n := range []string{"time-mia-out-" + tag, "time-owner-out-" + tag, "time-owner-free-" + tag} {
		if got[n] {
			t.Errorf("limited time list carries %q", n)
		}
	}
	if all := entries(free); !all["time-mia-out-"+tag] || !all["time-owner-free-"+tag] {
		t.Errorf("the same time list without the limit lacks entries: %v", all)
	}
	if run, err := sv.RunningTimers(limited, miaID); err != nil || len(run) != 0 {
		t.Errorf("limited caller sees another member's running timer on another project: %v %v", run, err)
	}
	if run, err := sv.RunningTimers(free, miaID); err != nil || len(run) == 0 {
		t.Errorf("the same caller without the limit: %v %v", run, err)
	}
	if _, err := sv.GetTimeEntry(limited, miaOut); err == nil {
		t.Error("limited caller opened another member's entry on another project")
	}
	if _, err := sv.GetTimeEntry(free, miaOut); err != nil {
		t.Errorf("the same caller without the limit: %v", err)
	}
	if _, err := sv.GetTimeEntry(limited, ownerFree); err == nil {
		t.Error("limited caller opened an entry that belongs to no project")
	}
	if _, err := sv.StopTimer(limited, work.StopInput{User: miaID}); err == nil {
		t.Error("limited caller stopped another member's timer on another project")
	}
	if run, err := sv.RunningTimers(free, miaID); err != nil || len(run) == 0 {
		t.Errorf("the other member's timer is no longer running: %v %v", run, err)
	}

	// 4b. The weekly sheet, the report and a manual entry.
	sheet, err := sv.Timesheet(limited, miaID, base.Format("2006-01-02"))
	if err != nil {
		t.Fatal(err)
	}
	if len(sheet.Entries) == 0 {
		t.Error("limited weekly sheet is empty")
	}
	for _, e := range sheet.Entries {
		if e.ProjectID == nil || *e.ProjectID != in.id {
			t.Errorf("limited weekly sheet carries %q of project %v", e.Description, e.ProjectID)
		}
	}
	if all, err := sv.Timesheet(free, miaID, base.Format("2006-01-02")); err != nil || len(all.Entries) <= len(sheet.Entries) {
		t.Errorf("the same weekly sheet without the limit: %v %v", all, err)
	}
	rep, err := sv.TimeReport(limited, work.ReportQuery{From: from, To: day, GroupBy: "project"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Rows) != 1 || rep.Rows[0].Key != in.id {
		t.Errorf("limited report: %+v", rep.Rows)
	}
	if elsewhere, err := sv.TimeReport(limited, work.ReportQuery{From: from, To: day, GroupBy: "project", Projects: []string{out.id}}); err != nil || len(elsewhere.Rows) != 0 {
		t.Errorf("limited report asked for the other project: %+v %v", elsewhere, err)
	}
	if all, err := sv.TimeReport(free, work.ReportQuery{From: from, To: day, GroupBy: "project"}); err != nil || len(all.Rows) < 3 || all.Total.Seconds <= rep.Total.Seconds {
		t.Errorf("the same report without the limit: %v %v", all, err)
	}
	what, minutes := "no-project-"+tag, 5
	if _, err := sv.LogTime(limited, work.LogInput{Description: &what, Minutes: &minutes}); err == nil {
		t.Error("limited caller logged time on no project")
	}

	// 4c. A customer and a member held to one project by a token: the delta and the issue list carry that
	// project and nothing else; the same callers without the limit read what their role reads.
	issueTitles := func(ctx context.Context) map[string]bool {
		list, err := reports.List(ctx, a.SQLDB, ws, reports.Filter{IncludeBoard: true, Limit: 500})
		if err != nil {
			t.Fatal(err)
		}
		set := map[string]bool{}
		for _, r := range list {
			set[r.Title] = true
		}
		return set
	}
	for who, id := range map[string]string{"customer": custID, "member": miaID} {
		lim, all := scopeFor(id, []string{in.id}), scopeFor(id, nil)
		wantLoose := who == "member" // a member reads the workspace-level issues, a customer never does
		for _, from := range []time.Time{{}, since} {
			page, err := sv.Sync(lim, from)
			if err != nil {
				t.Fatal(err)
			}
			set := syncTitles(page)
			for _, w := range []string{in.name, in.task, in.comment, in.issue} {
				if !set[w] {
					t.Errorf("%s on a one-project token: the delta lacks %q", who, w)
				}
			}
			for _, n := range []string{out.name, out.task, out.comment, out.issue, loose} {
				if set[n] {
					t.Errorf("%s on a one-project token: the delta carries %q, outside the project", who, n)
				}
			}
			if len(page.Deletions) != 0 {
				t.Errorf("%s on a one-project token: tombstones %v", who, page.Deletions)
			}
			page, err = sv.Sync(all, from)
			if err != nil {
				t.Fatal(err)
			}
			set = syncTitles(page)
			for _, w := range []string{in.name, out.name, in.task, out.task, in.comment, out.comment, in.issue, out.issue} {
				if !set[w] {
					t.Errorf("%s without the limit: the delta lacks %q", who, w)
				}
			}
			if set[loose] != wantLoose {
				t.Errorf("%s without the limit: the workspace-level issue is carried = %v, want %v", who, set[loose], wantLoose)
			}
		}
		if got := issueTitles(lim); !got[in.issue] || got[out.issue] || got[loose] {
			t.Errorf("%s on a one-project token: issue list %v", who, got)
		}
		if got := issueTitles(all); !got[in.issue] || !got[out.issue] || got[loose] != wantLoose {
			t.Errorf("%s without the limit: issue list %v", who, got)
		}
	}

	// 5. The same, through the tools an agent holds.
	scopes := []string{"projects:read", "tasks:read", "time:read", "time:manage", "issues:read"}
	tok := owner.must("POST", "/api/w/mcp_tokens", map[string]any{"name": "one project", "scopes": scopes, "projects": []string{in.id}}, 201)
	agent := newClient(t, srv.URL)
	agent.bearer = tok["plaintext"].(string)
	call := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		code, res, _ := rpc(t, agent, "tools/call", map[string]any{"name": tool, "arguments": args})
		if code != 200 || res["error"] != nil {
			t.Fatalf("%s: %d %v", tool, code, res)
		}
		r := res["result"].(map[string]any)
		text := r["content"].([]any)[0].(map[string]any)["text"].(string)
		isErr, _ := r["isError"].(bool)
		return text, isErr
	}
	if text, _ := call("list_tasks", map[string]any{}); !strings.Contains(text, in.task) || strings.Contains(text, out.task) {
		t.Errorf("list_tasks with a one-project token: %q", text)
	}
	if text, isErr := call("get_task", map[string]any{"key": out.key}); !isErr && strings.Contains(text, out.task) {
		t.Errorf("get_task reached another project: %q", text)
	}
	if text, _ := call("list_time_entries", map[string]any{"user": "*", "from": from, "to": day}); strings.Contains(text, "time-mia-out-"+tag) || strings.Contains(text, "time-owner-out-"+tag) {
		t.Errorf("list_time_entries with a one-project token: %q", text)
	}
}
