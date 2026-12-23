package moodle

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const assignmentEditTestHTML = `<html><body>
<form method="post" action="/moodle/mod/assign/view.php" id="mform1">
  <input type="hidden" name="lastmodified" value="1700000000">
  <input type="hidden" name="id" value="990015">
  <input type="hidden" name="userid" value="700001">
  <input type="hidden" name="action" value="savesubmission">
  <input type="hidden" name="sesskey" value="SK123">
  <input type="hidden" name="_qf__mod_assign_submission_form" value="1">
  <input type="hidden" name="mform_isexpanded_id_submissionheader" value="1">
  <input value="424242" name="files_filemanager" type="hidden" id="id_files_filemanager">
  <input type="submit" name="submitbutton" value="Сохранить">
  <input type="submit" name="cancel" value="Отмена">
</form>
<script>
M.form_filemanager.init(Y, {"path":[{"name":"Файлы","path":"\/"}],"itemid":424242,"list":[],"filecount":0,"mainfile":"","maxbytes":"5242880","maxfiles":"1","client_id":"client-abc","subdirs":1,"target":"id_files_filemanager","accepted_types":["*"],"return_types":10,"context":{"id":990001,"contextlevel":70,"instanceid":"990015","path":"\/1\/2\/3\/4\/990001","depth":"5","locked":false},"areamaxbytes":-1,"author":"Иванов Иван"});
Y.use('core_filepicker', function(Y) { M.core_filepicker.set_templates(Y, {"repositories":{"3":{"id":"3","name":"Недавно использованные файлы","type":"recent"},"4":{"id":"4","name":"Загрузить файл","type":"upload"},"5":{"id":"5","name":"По URL","type":"url"}}}); });
</script>
</body></html>`

const assignmentSubmittedTestHTML = `<html><body>
<div class="submissionstatustable"><table class="generaltable"><tbody>
<tr><th>Состояние ответа на задание</th><td class="submissionstatussubmitted cell c1">Отправлено для оценивания</td></tr>
<tr><th>Состояние оценивания</th><td class="submissionnotgraded">Не оценено</td></tr>
</tbody></table></div></body></html>`

const assignmentDraftSubmitTestHTML = `<html><body>
<form method="post" action="/moodle/mod/assign/view.php">
  <input type="hidden" name="id" value="990015">
  <input type="hidden" name="userid" value="700001">
  <input type="hidden" name="action" value="submit">
  <input type="hidden" name="sesskey" value="SK123">
  <button type="submit" name="submitbutton" value="Отправить">Отправить</button>
</form>
<div class="submissionstatustable"><table class="generaltable"><tbody>
<tr><th>Состояние ответа на задание</th><td class="submissionstatusdraft cell c1">Черновик (не отправлен)</td></tr>
</tbody></table></div></body></html>`

type assignTestMoodle struct {
	t          *testing.T
	mu         sync.Mutex
	uploads    int
	saves      int
	finals     int
	fileName   string
	fileData   []byte
	fields     map[string][]string
	uploadErr  string
	noForm     bool
	emptyPage  bool
	finalStep  bool
	noSesskey  bool
	onlineText bool
	fileExists bool
}

func newAssignTestServer(t *testing.T, state *assignTestMoodle) *httptest.Server {
	t.Helper()
	state.t = t
	var srv *httptest.Server
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/moodle/mod/assign/view.php":
			if r.Method == http.MethodGet {
				state.serveView(w, r)
				return
			}
			state.serveSubmit(w, r)
		case "/moodle/repository/repository_ajax.php":
			state.serveUpload(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	srv = httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func (s *assignTestMoodle) serveView(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	s.mu.Lock()
	saves, finals, finalStep := s.saves, s.finals, s.finalStep
	noForm, emptyPage := s.noForm, s.emptyPage
	s.mu.Unlock()
	switch {
	case r.URL.Query().Get("action") == "editsubmission":
		if emptyPage {
			_, _ = w.Write([]byte("<html><body>Чужая страница</body></html>"))
			return
		}
		if noForm {
			_, _ = w.Write([]byte("<html><body><form><input name=x value=1></form></body></html>"))
			return
		}
		html := assignmentEditTestHTML
		if s.noSesskey {
			html = strings.Replace(html, `  <input type="hidden" name="sesskey" value="SK123">`+"\n", "", 1)
		}
		if s.onlineText {
			html = strings.Replace(html, "</form>", `  <textarea name="onlinetext_editor[text]"></textarea>
</form>`, 1)
		}
		_, _ = w.Write([]byte(html))
	case finals > 0:
		_, _ = w.Write([]byte(assignmentSubmittedTestHTML))
	case saves > 0 && finalStep:
		_, _ = w.Write([]byte(assignmentDraftSubmitTestHTML))
	case saves > 0:
		_, _ = w.Write([]byte(assignmentSubmittedTestHTML))
	default:
		_, _ = w.Write([]byte("<html><body>view</body></html>"))
	}
}

func (s *assignTestMoodle) serveSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.t.Errorf("parse form: %v", err)
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fields = r.PostForm
	switch r.FormValue("action") {
	case "savesubmission":
		s.saves++
		if r.FormValue("sesskey") != "SK123" || r.FormValue("id") != "990015" ||
			r.FormValue("userid") != "700001" || r.FormValue("lastmodified") != "1700000000" ||
			r.FormValue("files_filemanager") != "424242" ||
			r.FormValue("_qf__mod_assign_submission_form") != "1" ||
			r.FormValue("submitbutton") != "Сохранить" || s.uploads != 1 {
			s.t.Errorf("savesubmission fields: %v uploads=%d", r.PostForm, s.uploads)
			http.Error(w, "bad savesubmission", http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, "/moodle/mod/assign/view.php?id=990015&action=view", http.StatusSeeOther)
	case "submit":
		s.finals++
		if r.FormValue("sesskey") != "SK123" || r.FormValue("id") != "990015" ||
			r.FormValue("submitbutton") != "Отправить" {
			s.t.Errorf("submit fields: %v", r.PostForm)
			http.Error(w, "bad submit", http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, "/moodle/mod/assign/view.php?id=990015&action=view", http.StatusSeeOther)
	default:
		http.Error(w, "unexpected action", http.StatusBadRequest)
	}
}

func (s *assignTestMoodle) serveUpload(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	errMsg := s.uploadErr
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if errMsg != "" {
		_, _ = w.Write([]byte(`{"error":"` + errMsg + `"}`))
		return
	}
	if s.fileExists {
		s.mu.Lock()
		s.uploads++
		s.fileName = "lab_test.ipynb"
		s.mu.Unlock()
		_, _ = w.Write([]byte(`{"event":"fileexists","file":"lab_test.ipynb"}`))
		return
	}
	if r.Method != http.MethodPost || r.URL.Query().Get("action") != "upload" {
		http.Error(w, "bad upload request", http.StatusBadRequest)
		return
	}
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		s.t.Errorf("parse multipart: %v", err)
		http.Error(w, "bad multipart", http.StatusBadRequest)
		return
	}
	want := map[string]string{
		"repo_id": "4", "env": "filemanager", "sesskey": "SK123", "maxbytes": "5242880",
		"ctx_id": "990001", "client_id": "client-abc", "itemid": "424242",
		"savepath": "/", "title": "lab_test.ipynb", "author": "Иванов Иван",
	}
	for k, v := range want {
		if got := r.FormValue(k); got != v {
			s.t.Errorf("upload field %s = %q, want %q", k, got, v)
		}
	}
	file, hdr, err := r.FormFile("repo_upload_file")
	if err != nil {
		s.t.Errorf("upload file: %v", err)
		http.Error(w, "no file", http.StatusBadRequest)
		return
	}
	defer func() { _ = file.Close() }()
	data, _ := io.ReadAll(file)
	s.mu.Lock()
	s.uploads++
	s.fileName = hdr.Filename
	s.fileData = data
	s.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"url":  "https://do.ssau.ru/moodle/draftfile.php/1/user/draft/424242/" + hdr.Filename,
		"id":   424242,
		"file": hdr.Filename,
	})
}

func newAssignClient(t *testing.T, base string) *Client {
	t.Helper()
	c, err := New(base)
	if err != nil {
		t.Fatal(err)
	}
	c.setSesskey("SK123")
	return c
}

func TestSubmitAssignment(t *testing.T) {
	state := &assignTestMoodle{}
	srv := newAssignTestServer(t, state)
	c := newAssignClient(t, srv.URL+"/moodle")
	data := []byte("notebook-bytes")
	res, err := c.SubmitAssignment(context.Background(), 990015, "lab_test.ipynb", data)
	if err != nil {
		t.Fatal(err)
	}
	if res.CMID != 990015 || res.FileName != "lab_test.ipynb" || res.Size != int64(len(data)) ||
		res.Status != "submitted" || !res.Submitted {
		t.Fatalf("результат: %+v", res)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.uploads != 1 || state.saves != 1 || state.finals != 0 {
		t.Fatalf("запросы: uploads=%d saves=%d finals=%d", state.uploads, state.saves, state.finals)
	}
	if state.fileName != "lab_test.ipynb" || string(state.fileData) != string(data) {
		t.Fatalf("загруженный файл: %q %q", state.fileName, state.fileData)
	}
}

func TestSubmitAssignmentFinalSubmit(t *testing.T) {
	state := &assignTestMoodle{finalStep: true}
	srv := newAssignTestServer(t, state)
	c := newAssignClient(t, srv.URL+"/moodle")
	res, err := c.SubmitAssignment(context.Background(), 990015, "lab_test.ipynb", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Submitted || res.Status != "submitted" {
		t.Fatalf("результат: %+v", res)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.saves != 1 || state.finals != 1 || state.uploads != 1 {
		t.Fatalf("запросы: uploads=%d saves=%d finals=%d", state.uploads, state.saves, state.finals)
	}
}

func TestSubmitAssignmentErrors(t *testing.T) {
	t.Run("нет формы", func(t *testing.T) {
		state := &assignTestMoodle{noForm: true}
		srv := newAssignTestServer(t, state)
		c := newAssignClient(t, srv.URL+"/moodle")
		_, err := c.SubmitAssignment(context.Background(), 990015, "lab.ipynb", []byte("x"))
		if !errors.Is(err, ErrAssignmentForm) {
			t.Fatalf("ошибка: %v", err)
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.uploads != 0 || state.saves != 0 {
			t.Fatalf("без формы были POST: uploads=%d saves=%d", state.uploads, state.saves)
		}
	})
	t.Run("чужая страница", func(t *testing.T) {
		state := &assignTestMoodle{emptyPage: true}
		srv := newAssignTestServer(t, state)
		c := newAssignClient(t, srv.URL+"/moodle")
		_, err := c.SubmitAssignment(context.Background(), 990015, "lab.ipynb", []byte("x"))
		if !errors.Is(err, ErrAssignmentForm) {
			t.Fatalf("ошибка: %v", err)
		}
	})
	t.Run("слишком большой файл", func(t *testing.T) {
		state := &assignTestMoodle{}
		srv := newAssignTestServer(t, state)
		c := newAssignClient(t, srv.URL+"/moodle")
		_, err := c.SubmitAssignment(context.Background(), 990015, "big.ipynb", make([]byte, 5242881))
		if !errors.Is(err, ErrAssignmentFileTooLarge) {
			t.Fatalf("ошибка: %v", err)
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.uploads != 0 || state.saves != 0 {
			t.Fatalf("до проверки размера были POST: uploads=%d saves=%d", state.uploads, state.saves)
		}
	})
	t.Run("upload отклонён", func(t *testing.T) {
		state := &assignTestMoodle{uploadErr: "Файл слишком большой"}
		srv := newAssignTestServer(t, state)
		c := newAssignClient(t, srv.URL+"/moodle")
		_, err := c.SubmitAssignment(context.Background(), 990015, "lab.ipynb", []byte("x"))
		if !errors.Is(err, ErrAssignmentUpload) || !strings.Contains(err.Error(), "Файл слишком большой") {
			t.Fatalf("ошибка: %v", err)
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.saves != 0 {
			t.Fatalf("после отклонённого upload ушёл savesubmission: %d", state.saves)
		}
	})
	t.Run("плохие аргументы", func(t *testing.T) {
		c, _ := New("http://127.0.0.1:1/moodle")
		if _, err := c.SubmitAssignment(context.Background(), 0, "a", []byte("x")); !errors.Is(err, ErrAssignmentBadInput) {
			t.Fatalf("cmid=0: %v", err)
		}
		if _, err := c.SubmitAssignment(context.Background(), 1, "../", []byte("x")); !errors.Is(err, ErrAssignmentBadInput) {
			t.Fatalf("пустое имя: %v", err)
		}
		if _, err := c.SubmitAssignment(context.Background(), 1, "a", nil); !errors.Is(err, ErrAssignmentBadInput) {
			t.Fatalf("пустые данные: %v", err)
		}
	})
}

func TestSubmitAssignmentSesskeyFallback(t *testing.T) {
	state := &assignTestMoodle{noSesskey: true}
	srv := newAssignTestServer(t, state)
	c := newAssignClient(t, srv.URL+"/moodle")
	if _, err := c.SubmitAssignment(context.Background(), 990015, "lab_test.ipynb", []byte("x")); err != nil {
		t.Fatalf("fallback sesskey: %v", err)
	}
}

func TestSubmitAssignmentFileExistsRetry(t *testing.T) {
	state := &assignTestMoodle{fileExists: true}
	srv := newAssignTestServer(t, state)
	c := newAssignClient(t, srv.URL+"/moodle")
	res, err := c.SubmitAssignment(context.Background(), 990015, "lab_test.ipynb", []byte("x"))
	if err != nil {
		t.Fatalf("fileexists должен считаться уже загруженным: %v", err)
	}
	if !res.Submitted {
		t.Fatalf("результат: %+v", res)
	}
}

func TestSubmitAssignmentUnsupported(t *testing.T) {
	state := &assignTestMoodle{onlineText: true}
	srv := newAssignTestServer(t, state)
	c := newAssignClient(t, srv.URL+"/moodle")
	_, err := c.SubmitAssignment(context.Background(), 990015, "lab_test.ipynb", []byte("x"))
	if !errors.Is(err, ErrAssignmentUnsupported) {
		t.Fatalf("ошибка: %v, ожидался ErrAssignmentUnsupported", err)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.uploads != 0 || state.saves != 0 {
		t.Fatalf("после отказа были POST: uploads=%d saves=%d", state.uploads, state.saves)
	}
}

func TestAssignmentFileManagerParser(t *testing.T) {
	fm, err := parseAssignmentFileManager([]byte(assignmentEditTestHTML))
	if err != nil {
		t.Fatal(err)
	}
	if fm.itemID != 424242 || fm.clientID != "client-abc" || fm.ctxID != 990001 ||
		fm.author != "Иванов Иван" || fm.maxBytes != 5242880 || fm.maxFiles != 1 {
		t.Fatalf("filemanager: %+v", fm)
	}
	if _, err := parseAssignmentFileManager([]byte("<html></html>")); err == nil {
		t.Fatal("ожидалась ошибка без init")
	}
}
