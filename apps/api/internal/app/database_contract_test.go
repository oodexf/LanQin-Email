package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func TestExternalDatabaseContract(t *testing.T) {
	tests := []struct {
		name   string
		driver string
		dsnEnv string
	}{
		{name: "postgres", driver: databaseDriverPostgres, dsnEnv: "LANQIN_TEST_POSTGRES_DSN"},
		{name: "mysql", driver: databaseDriverMySQL, dsnEnv: "LANQIN_TEST_MYSQL_DSN"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dsn := os.Getenv(tt.dsnEnv)
			if dsn == "" {
				t.Skipf("%s is not configured", tt.dsnEnv)
			}
			dataDir := t.TempDir()
			cfg := Config{
				CookieName:      "lanqin_test",
				SessionTTLHours: 24,
				DBDriver:        tt.driver,
				DBDSN:           dsn,
				DataDir:         dataDir,
				AdminEmail:      "admin@contract.test",
				AdminPassword:   "ContractPassword123!",
			}

			a, err := New(cfg, slog.New(slog.NewTextHandler(os.Stderr, nil)))
			if err != nil {
				t.Fatalf("initialize %s: %v", tt.driver, err)
			}
			if a.messageSearchFTS {
				t.Fatal("external database must use the portable search fallback")
			}
			assertExternalDatabaseContract(t, a)
			t.Run("site appearance layouts", func(t *testing.T) { assertUILayoutDatabaseContract(t, a) })
			t.Run("signed React themes", func(t *testing.T) { assertThemeLifecycle(t, a) })
			t.Run("personal React themes", func(t *testing.T) { assertThemePreferenceContract(t, a) })
			t.Run("community theme revocation", func(t *testing.T) {
				assertCommunityLifecycle(t, communityFixtureFor(t, a))
			})
			t.Run("remote theme switch", func(t *testing.T) { assertThemeRemoteContract(t, a) })
			t.Run("site appearance branding", func(t *testing.T) { assertSiteBrandingDatabaseContract(t, a) })
			t.Run("mail access queries", func(t *testing.T) {
				assertExternalMailAccessContract(t, a)
			})
			t.Run("encrypted backup destinations", func(t *testing.T) {
				assertBackupDestinationDatabaseContract(t, a)
			})
			t.Run("encrypted backup upload queue", func(t *testing.T) {
				assertBackupUploadDatabaseContract(t, a)
			})
			t.Run("encrypted backup schedules", func(t *testing.T) { assertBackupScheduleDatabaseContract(t, a) })
			t.Run("encrypted backup password configuration", func(t *testing.T) { assertBackupEncryptionDatabaseContract(t, a) })
			t.Run("encrypted backup retention", func(t *testing.T) { assertBackupRetentionDatabaseContract(t, a) })
			t.Run("encrypted backup restore admission", func(t *testing.T) { assertBackupRestoreDatabaseContract(t, a) })
			t.Run("encrypted resumable backup transfers", func(t *testing.T) { assertBackupTransferDatabaseContract(t, a) })
			t.Run("encrypted independent backup discovery", func(t *testing.T) { assertBackupDiscoveryDatabaseContract(t, a) })
			t.Run("explicit permission group replaces regular fallback", func(t *testing.T) {
				assertExplicitPermissionGroupDatabaseContract(t, a)
			})
			t.Run("mailbox count quota releases deleted mailboxes", func(t *testing.T) {
				assertMailboxCountQuotaContract(t, a)
			})
			t.Run("concurrent folder IMAP counters", func(t *testing.T) {
				assertConcurrentFolderIMAPCounters(t, a)
			})
			t.Run("concurrent mailbox daily quota", func(t *testing.T) {
				if tt.driver != databaseDriverPostgres {
					t.Skip("PostgreSQL statement-snapshot regression")
				}
				t.Run("commit consumes the slot", func(t *testing.T) {
					assertPostgresConcurrentMailboxDailyQuota(t, a, true)
				})
				t.Run("rollback preserves the slot", func(t *testing.T) {
					assertPostgresConcurrentMailboxDailyQuota(t, a, false)
				})
				t.Run("owned count without daily limit", func(t *testing.T) {
					assertPostgresConcurrentMailboxQuota(t, a, true, false)
				})
				t.Run("owned count after rollback", func(t *testing.T) {
					assertPostgresConcurrentMailboxQuota(t, a, false, false)
				})
			})
			t.Run("external SMTP sends", func(t *testing.T) { assertExternalSMTPDatabaseContract(t, a) })
			t.Run("external mail OAuth state cleanup", func(t *testing.T) {
				f := newExternalMailOAuthFixtureForApp(t, a)
				assertExternalMailOAuthStateCleanup(t, f)
				assertExternalMailOAuthConcurrentStartsStayBounded(t, f)
			})
			fresh := externalSchemaFingerprint(t, a.db, tt.driver)
			if err := a.Close(); err != nil {
				t.Fatalf("close first app: %v", err)
			}

			// Exercise a real V8 upgrade, not just a fresh-schema reopen.
			prepareExternalSchemaUpgrade(t, cfg, 8)
			cfg.DataDir = filepath.Join(dataDir, "upgrade")
			upgraded, err := New(cfg, slog.New(slog.NewTextHandler(os.Stderr, nil)))
			if err != nil {
				t.Fatalf("upgrade %s from V8: %v", tt.driver, err)
			}
			t.Run("upgraded invite defaults", func(t *testing.T) {
				defer func() {
					if err := upgraded.Close(); err != nil {
						t.Errorf("close upgraded app: %v", err)
					}
				}()
				assertUpgradedInviteDefaults(t, upgraded)
				assertExternalMailboxPushContract(t, upgraded)
			})

			// Every released schema version must upgrade to exactly the fresh schema.
			// V1 to V4 used to fail: their checks expected tables added later, and
			// their migrations created columns that V6 and V9 then added again.
			for _, from := range []int{1, 2, 3, 4, 7, 12} {
				t.Run(fmt.Sprintf("upgrade from V%d", from), func(t *testing.T) {
					prepareExternalSchemaUpgrade(t, cfg, from)
					assertExternalSchemaUpgradeMatches(t, cfg, filepath.Join(dataDir, fmt.Sprintf("upgrade-v%d", from)), fresh)
				})
			}
			t.Run("resume interrupted MySQL upgrade", func(t *testing.T) {
				if tt.driver != databaseDriverMySQL {
					t.Skip("PostgreSQL migrations are transactional")
				}
				// MySQL commits each DDL statement, so a crash in the middle of V9 leaves
				// its table and column in place without the V9 marker.
				prepareExternalSchemaUpgrade(t, cfg, 8)
				db, err := openDatabase(t.Context(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				for _, statement := range []string{
					"ALTER TABLE registration_invites ADD COLUMN permission_group_ids_json LONGTEXT NOT NULL DEFAULT ('[]')",
					postgresTableToMySQL(`CREATE TABLE mailbox_creation_events (
						id VARCHAR(64) PRIMARY KEY,
						user_id VARCHAR(64) NOT NULL REFERENCES users(id) ON DELETE CASCADE,
						mailbox_id VARCHAR(64) NOT NULL,
						created_at VARCHAR(35) NOT NULL
					)`),
				} {
					if _, err := db.ExecContext(t.Context(), statement); err != nil {
						t.Fatalf("simulate partial V9: %v", err)
					}
				}
				_ = db.Close()
				assertExternalSchemaUpgradeMatches(t, cfg, filepath.Join(dataDir, "resume-v9"), fresh)
			})

			t.Run("PR1 V13 upgrade", func(t *testing.T) {
				prepareExternalSchemaUpgrade(t, cfg, 13)
				assertExternalSchemaUpgradeMatches(t, cfg, filepath.Join(dataDir, "upgrade-v13"), fresh)
			})

			t.Run("resume interrupted MySQL V13 upgrade", func(t *testing.T) {
				if tt.driver != databaseDriverMySQL {
					t.Skip("PostgreSQL migrations are transactional")
				}
				prepareExternalSchemaUpgrade(t, cfg, 12)
				db, err := openDatabase(t.Context(), cfg)
				if err != nil {
					t.Fatal(err)
				}
				statements := externalSchemaV13Statements(tt.driver)
				// Crash after all columns and the table, before its expires index.
				for _, statement := range statements[:len(statements)-1] {
					if strings.HasPrefix(strings.TrimSpace(statement), "CREATE TABLE ") {
						statement = postgresTableToMySQL(statement)
					}
					if _, err := db.ExecContext(t.Context(), statement); err != nil {
						db.Close()
						t.Fatal(err)
					}
				}
				db.Close()
				assertExternalSchemaUpgradeMatches(t, cfg, filepath.Join(dataDir, "resume-v13"), fresh)
			})

			// Reopening validates upgrade idempotency and persisted seed data.
			cfg.DataDir = filepath.Join(dataDir, "reopen")
			reopened, err := New(cfg, slog.New(slog.NewTextHandler(os.Stderr, nil)))
			if err != nil {
				t.Fatalf("reopen %s: %v", tt.driver, err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			var count int
			if err := reopened.db.QueryRow(`SELECT COUNT(*) FROM users WHERE email=?`, cfg.AdminEmail).Scan(&count); err != nil || count != 1 {
				t.Fatalf("persisted administrator count=%d err=%v", count, err)
			}
			assertExternalMailboxPushContract(t, reopened)
		})
	}
}

// assertExternalMailAccessContract drives the mailbox list, user admin and
// mailbox sharing paths over HTTP so dialect-specific SQL (aggregates, LIKE
// escapes, bool parameters, string concatenation) runs on the external server.
func assertExternalMailAccessContract(t *testing.T, a *App) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ts := httptest.NewServer(a.Router())
	defer ts.Close()

	admin := &testClient{t: t, server: ts}
	if code := admin.do("POST", "/api/auth/login", map[string]string{"email": a.cfg.AdminEmail, "password": a.cfg.AdminPassword}, nil); code != http.StatusOK {
		t.Fatalf("admin login code=%d", code)
	}
	var users struct {
		Items []AdminUser `json:"items"`
	}
	if code := admin.do("GET", "/api/admin/users", nil, &users); code != http.StatusOK || len(users.Items) == 0 {
		t.Fatalf("admin users code=%d items=%+v", code, users.Items)
	}
	for _, path := range []string{"/api/mail/mailboxes", "/api/mail/mailboxes?owned=1"} {
		var mailboxes struct {
			Items []Mailbox `json:"items"`
		}
		if code := admin.do("GET", path, nil, &mailboxes); code != http.StatusOK || len(mailboxes.Items) == 0 {
			t.Fatalf("GET %s code=%d items=%+v", path, code, mailboxes.Items)
		}
	}
	var domains struct {
		Items []Domain `json:"items"`
	}
	if code := admin.do("GET", "/api/admin/domains", nil, &domains); code != http.StatusOK || len(domains.Items) == 0 {
		t.Fatalf("domains code=%d items=%+v", code, domains.Items)
	}
	ownerMailbox := createTestMailbox(t, admin, domains.Items[0].ID, "share-owner", "Share Owner", "Password123!", nil)
	targetMailbox := createTestMailbox(t, admin, domains.Items[0].ID, "share-target", "Share Target", "Password123!", nil)

	owner := &testClient{t: t, server: ts}
	if code := owner.do("POST", "/api/auth/login", map[string]string{"email": ownerMailbox.Address, "password": "Password123!"}, nil); code != http.StatusOK {
		t.Fatalf("owner login code=%d", code)
	}
	var shareUsers struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if code := owner.do("GET", "/api/me/share-users?q=share-target", nil, &shareUsers); code != http.StatusOK || len(shareUsers.Items) != 1 || shareUsers.Items[0].ID != targetMailbox.UserID {
		t.Fatalf("share user search code=%d items=%+v", code, shareUsers.Items)
	}
	// The underscore must match literally rather than as a LIKE wildcard.
	if code := owner.do("GET", "/api/me/share-users?q=share_target", nil, &shareUsers); code != http.StatusOK || len(shareUsers.Items) != 0 {
		t.Fatalf("escaped share user search code=%d items=%+v", code, shareUsers.Items)
	}
	var share MailboxShare
	if code := owner.do("POST", "/api/me/mailbox-shares", map[string]any{
		"mailboxId": ownerMailbox.ID, "sharedWithUserId": targetMailbox.UserID, "scope": "custom",
		"folderIds": []string{}, "labelIds": []string{}, "includeStarred": true, "allowAttachments": false, "expiresInDays": 0,
	}, &share); code != http.StatusCreated || !share.IncludeStarred || share.AllowAttachments {
		t.Fatalf("create share code=%d share=%+v", code, share)
	}
	if code := owner.do("POST", "/api/me/mailbox-shares/"+share.ID, map[string]any{
		"scope": "custom", "folderIds": []string{}, "labelIds": []string{}, "includeStarred": true, "allowAttachments": true, "version": share.Version,
	}, &share); code != http.StatusOK || !share.AllowAttachments {
		t.Fatalf("update share code=%d share=%+v", code, share)
	}

	target := &testClient{t: t, server: ts}
	if code := target.do("POST", "/api/auth/login", map[string]string{"email": targetMailbox.Address, "password": "Password123!"}, nil); code != http.StatusOK {
		t.Fatalf("target login code=%d", code)
	}
	var targetMailboxes struct {
		Items []Mailbox `json:"items"`
	}
	if code := target.do("GET", "/api/mail/mailboxes", nil, &targetMailboxes); code != http.StatusOK {
		t.Fatalf("target mailboxes code=%d", code)
	}
	foundShared := false
	for _, mailbox := range targetMailboxes.Items {
		foundShared = foundShared || (mailbox.ID == ownerMailbox.ID && mailbox.Access == "read" && mailbox.ShareIncludesStarred)
	}
	if !foundShared {
		t.Fatalf("shared mailbox missing: %+v", targetMailboxes.Items)
	}

	folderID, err := a.ensureFolder(ctx, ownerMailbox.ID, "Inbox")
	if err != nil {
		t.Fatal(err)
	}
	now := a.now().UTC().Format(time.RFC3339Nano)
	messageID := newID("msg")
	if _, err := a.db.ExecContext(ctx, `INSERT INTO messages(id,mailbox_id,folder_id,recipient_addr,message_uid,message_id,subject,from_addr,from_name,to_addrs,cc_addrs,bcc_addrs,sent_at,received_at,snippet,body_text,body_html,is_read,is_starred,has_attachments,size_bytes,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, messageID, ownerMailbox.ID, folderID, ownerMailbox.Address, newID("uid"), "<contract@example.test>", "starred", "sender@example.test", "Sender", "[]", "[]", "[]", now, now, "", "", "", 0, 1, 0, 0, now, now); err != nil {
		t.Fatal(err)
	}
	mb, err := a.mailboxByID(ctx, ownerMailbox.ID)
	if err != nil {
		t.Fatal(err)
	}
	access := &mailboxReadAccess{Mailbox: mb, ShareID: share.ID, Scope: "custom", IncludeStarred: true}
	if !a.mailboxShareCanReadMessage(ctx, access, messageID) {
		t.Fatal("starred message should be readable through an includeStarred share")
	}
	msg, ok := a.ruleMessageByID(ctx, messageID)
	if !ok || msg.From != "sender@example.test Sender" {
		t.Fatalf("rule message from = %q ok=%v", msg.From, ok)
	}
}

func assertExternalDatabaseContract(t *testing.T, a *App) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var adminID string
	if err := a.db.QueryRowContext(ctx, `SELECT id FROM users WHERE email=?`, a.cfg.AdminEmail).Scan(&adminID); err != nil {
		t.Fatalf("load seeded administrator: %v", err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := a.db.ExecContext(ctx, `INSERT INTO users(id,email,display_name,role,password_hash,disabled,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?)`, newID("usr"), a.cfg.AdminEmail, "Duplicate", "user", "unused", 0, now, now)
	if !isUniqueViolation(err) {
		t.Fatalf("duplicate email error=%v, want unique violation", err)
	}
	adminUser, err := a.adminUserByID(ctx, adminID)
	if err != nil {
		t.Fatalf("load administrator with mailbox aggregate: %v", err)
	}
	if adminUser.MailboxCount != 1 || len(adminUser.Mailboxes) != 1 || adminUser.Mailboxes[0] != a.cfg.AdminEmail {
		t.Fatalf("administrator mailboxes = %d %v, want [%s]", adminUser.MailboxCount, adminUser.Mailboxes, a.cfg.AdminEmail)
	}
	listRec := httptest.NewRecorder()
	a.handleListUsers(listRec, httptest.NewRequest(http.MethodGet, "/api/admin/users", nil).WithContext(ctx))
	if listRec.Code != http.StatusOK {
		t.Fatalf("list users status = %d body=%s", listRec.Code, listRec.Body.String())
	}
	template, err := a.mailTemplate(ctx, smtpTestTemplateKey)
	if err != nil || template.Key != smtpTestTemplateKey {
		t.Fatalf("load default mail template: template=%+v err=%v", template, err)
	}

	groupID := newID("grp")
	systemColumn := permissionGroupSystemColumnSQL(a.cfg.DBDriver)
	if _, err := a.db.ExecContext(ctx, `INSERT INTO permission_groups(id,name,description,permissions_json,limits_json,`+systemColumn+`,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?)`, groupID, groupID, "", "[]", "{}", 0, now, now); err != nil {
		t.Fatalf("insert permission group: %v", err)
	}
	group, err := a.permissionGroupByID(ctx, groupID)
	if err != nil || group.ID != groupID || group.System {
		t.Fatalf("load permission group: group=%+v err=%v", group, err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO user_permission_groups(user_id,group_id,created_at) VALUES(?,?,?)`, adminID, groupID, now); err != nil {
		t.Fatalf("insert permission membership: %v", err)
	}
	if _, err := a.db.ExecContext(ctx, `DELETE FROM permission_groups WHERE id=?`, groupID); err != nil {
		t.Fatalf("delete permission group: %v", err)
	}
	var membershipCount int
	if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_permission_groups WHERE group_id=?`, groupID).Scan(&membershipCount); err != nil {
		t.Fatalf("check foreign-key cascade: %v", err)
	}
	if membershipCount != 0 {
		t.Fatalf("foreign-key cascade left %d memberships", membershipCount)
	}

	assertExternalDeliveryCascade(t, ctx, a, adminID, now)
	assertExternalMailboxPushContract(t, a)
	assertOAuthIdentityContract(t, ctx, a)
	assertRegistrationInviteContract(t, ctx, a, adminID)
	assertDomainCollectionContract(t, a)
	assertExternalMailV13Contract(t, a)

	var migrationCount int
	if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version=?`, externalSchemaVersion).Scan(&migrationCount); err != nil {
		t.Fatalf("load schema version: %v", err)
	}
	if migrationCount != 1 {
		t.Fatalf("schema version rows=%d, want 1", migrationCount)
	}
	if err := a.db.QueryRowContext(ctx, `SELECT id FROM users WHERE id=?`, "missing").Scan(new(string)); err != sql.ErrNoRows {
		t.Fatalf("missing row error=%v, want sql.ErrNoRows", err)
	}
}

func TestSQLiteOAuthIdentityContract(t *testing.T) {
	a := newTestApp(t)
	assertOAuthIdentityContract(t, context.Background(), a)
}

func TestSQLiteFolderIMAPCountersContract(t *testing.T) {
	assertConcurrentFolderIMAPCounters(t, newTestApp(t))
}

func TestSQLiteRegistrationInviteContract(t *testing.T) {
	a := newTestApp(t)
	admin, _ := defaultAdminUserAndMailbox(t, a)
	assertRegistrationInviteContract(t, context.Background(), a, admin.ID)
}

func assertRegistrationInviteContract(t *testing.T, ctx context.Context, a *App, adminID string) {
	t.Helper()
	now := a.now().UTC().Format(time.RFC3339Nano)
	if _, err := a.db.ExecContext(ctx, `INSERT INTO registration_invites(id,code,max_uses,used_count,created_by,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`, newID("inv"), "CONTRACT-CODE", 2, 0, adminID, now, now); err != nil {
		t.Fatalf("insert registration invite: %v", err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO registration_invites(id,code,max_uses,used_count,created_by,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`, newID("inv"), "CONTRACT-CODE", 2, 0, adminID, now, now); !isUniqueViolation(err) {
		t.Fatalf("duplicate registration invite error=%v, want unique violation", err)
	}
}

func assertOAuthIdentityContract(t *testing.T, ctx context.Context, a *App) {
	t.Helper()
	now := a.now().UTC().Format(time.RFC3339Nano)
	userID := newID("usr")
	if _, err := a.db.ExecContext(ctx, `INSERT INTO users(id,email,display_name,role,password_hash,disabled,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`, userID, userID+"@oauth.test", "OAuth Contract", "user", "unused", 0, now, now); err != nil {
		t.Fatalf("insert OAuth contract user: %v", err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO oauth_identities(provider,subject,user_id,username,created_at,updated_at) VALUES(?,?,?,?,?,?)`, linuxDoProvider, "contract-subject", userID, "contract", now, now); err != nil {
		t.Fatalf("insert OAuth identity: %v", err)
	}
	if _, err := a.db.ExecContext(ctx, `INSERT INTO oauth_identities(provider,subject,user_id,username,created_at,updated_at) VALUES(?,?,?,?,?,?)`, linuxDoProvider, "other-subject", userID, "other", now, now); !isUniqueViolation(err) {
		t.Fatalf("duplicate user/provider error=%v, want unique violation", err)
	}
	stateHash := hashToken("contract-state")
	if _, err := a.db.ExecContext(ctx, `INSERT INTO oauth_login_states(token_hash,purpose,user_id,expires_at,created_at) VALUES(?,?,?,?,?)`, stateHash, "link", userID, a.now().UTC().Add(time.Minute).Format(time.RFC3339Nano), now); err != nil {
		t.Fatalf("insert OAuth state: %v", err)
	}
	if _, err := a.db.ExecContext(ctx, `DELETE FROM users WHERE id=?`, userID); err != nil {
		t.Fatalf("delete OAuth contract user: %v", err)
	}
	for table, target := range map[string][2]string{
		"oauth_identities":   {"subject", "contract-subject"},
		"oauth_login_states": {"token_hash", stateHash},
	} {
		column, value := target[0], target[1]
		var count int
		if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE `+column+`=?`, value).Scan(&count); err != nil || count != 0 {
			t.Fatalf("OAuth cascade %s count=%d err=%v", table, count, err)
		}
	}
}

func assertExternalDeliveryCascade(t *testing.T, ctx context.Context, a *App, adminID, now string) {
	t.Helper()
	var domainID string
	if err := a.db.QueryRowContext(ctx, `SELECT id FROM domains WHERE name=?`, "contract.test").Scan(&domainID); err != nil {
		t.Fatalf("load seeded domain: %v", err)
	}
	mailboxID := newID("mbx")
	if _, err := a.db.ExecContext(ctx, `INSERT INTO mailboxes(id,user_id,domain_id,local_part,address,display_name,password_hash,quota_mb,status,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, mailboxID, adminID, domainID, mailboxID, mailboxID+"@contract.test", "Contract", "unused", 1, "active", now, now); err != nil {
		t.Fatalf("insert cascade mailbox: %v", err)
	}
	queueID := newID("queue")
	if _, err := a.db.ExecContext(ctx, `INSERT INTO send_queue(id,user_id,mailbox_id,source,mail_from,header_from,recipients_json,mime_base64,status,next_attempt_at,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, queueID, adminID, mailboxID, "contract", mailboxID+"@contract.test", mailboxID+"@contract.test", "[]", "", "delivered", now, now, now); err != nil {
		t.Fatalf("insert cascade send queue: %v", err)
	}
	deliveryID := newID("delivery")
	if _, err := a.db.ExecContext(ctx, `INSERT INTO delivery_events(id,external_id,provider,queue_id,recipient,status,occurred_at,created_at)
		VALUES(?,?,?,?,?,?,?,?)`, deliveryID, deliveryID, "contract", queueID, "recipient@example.test", "delivered", now, now); err != nil {
		t.Fatalf("insert cascade delivery event: %v", err)
	}
	outboxID := newID("outbox")
	if _, err := a.db.ExecContext(ctx, `INSERT INTO status_webhook_outbox(id,event_key,event_type,mailbox_id,payload_json,next_attempt_at,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?)`, outboxID, outboxID, "contract", mailboxID, "{}", now, now, now); err != nil {
		t.Fatalf("insert cascade webhook: %v", err)
	}
	if _, err := a.db.ExecContext(ctx, `DELETE FROM mailboxes WHERE id=?`, mailboxID); err != nil {
		t.Fatalf("delete cascade mailbox: %v", err)
	}
	for table, id := range map[string]string{
		"delivery_events":       deliveryID,
		"send_queue":            queueID,
		"status_webhook_outbox": outboxID,
	} {
		var count int
		if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE id=?`, id).Scan(&count); err != nil || count != 0 {
			t.Fatalf("cascade cleanup %s count=%d err=%v", table, count, err)
		}
	}
}

// The contract DSNs must point at dedicated test databases. Downgrade only the
// post-V8 additions after closing the app so its workers cannot race the fixture.
// prepareExternalSchemaUpgrade turns a fresh database back into one at schema
// version `from` by undoing, newest first, what each later migration added. The
// result matches what the released code of that version created (checked against
// databases initialized by the historical commits).
func prepareExternalSchemaUpgrade(t *testing.T, cfg Config, from int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db, err := openDatabase(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	indexSuffix := ""
	if cfg.DBDriver == databaseDriverMySQL {
		indexSuffix = " ON sessions"
	}
	steps := []struct {
		version    int
		statements []string
	}{
		{14, []string{"ALTER TABLE telegram_notification_outbox DROP COLUMN ai_status"}},
		{13, []string{"ALTER TABLE send_queue DROP COLUMN sent_copy_attempt_count", "ALTER TABLE send_queue DROP COLUMN subject", "DROP TABLE external_mail_oauth_states", "ALTER TABLE external_imap_accounts DROP COLUMN provider_preset", "ALTER TABLE external_imap_accounts DROP COLUMN auth_status", "ALTER TABLE external_imap_accounts DROP COLUMN oauth_subject", "ALTER TABLE external_imap_accounts DROP COLUMN oauth_generation", "ALTER TABLE external_imap_accounts DROP COLUMN smtp_host", "ALTER TABLE external_imap_accounts DROP COLUMN smtp_port", "ALTER TABLE external_imap_accounts DROP COLUMN smtp_tls_mode", "ALTER TABLE external_imap_accounts DROP COLUMN smtp_username", "ALTER TABLE external_imap_accounts DROP COLUMN smtp_password_ciphertext", "ALTER TABLE external_imap_accounts DROP COLUMN send_enabled", "ALTER TABLE external_imap_accounts DROP COLUMN sent_copy_mode", "ALTER TABLE send_queue DROP COLUMN route", "ALTER TABLE send_queue DROP COLUMN external_account_id", "ALTER TABLE send_queue DROP COLUMN sent_copy_status"}},
		{12, []string{"DROP TABLE mailbox_push_requests", "DROP TABLE domain_collections", "DROP TABLE domain_collection_audit", "DROP TABLE local_delivery_jobs"}},
		{11, []string{"ALTER TABLE smtp_send_events DROP COLUMN recipients"}},
		{10, []string{"DROP INDEX idx_sessions_user" + indexSuffix, "DROP INDEX idx_sessions_expires" + indexSuffix, "ALTER TABLE users DROP COLUMN two_factor_last_counter"}},
		{9, []string{"DROP TABLE mailbox_creation_events", "ALTER TABLE registration_invites DROP COLUMN permission_group_ids_json"}},
		{8, []string{"ALTER TABLE users DROP COLUMN mailboxes_created_total", "ALTER TABLE users DROP COLUMN mailbox_quota_bonus"}},
		{7, []string{"ALTER TABLE messages DROP COLUMN thread_id"}},
		{6, []string{
			"ALTER TABLE send_queue DROP COLUMN lease_owner", "ALTER TABLE send_queue DROP COLUMN lease_token", "ALTER TABLE send_queue DROP COLUMN lease_until",
			"ALTER TABLE status_webhook_outbox DROP COLUMN lease_owner", "ALTER TABLE status_webhook_outbox DROP COLUMN lease_token", "ALTER TABLE status_webhook_outbox DROP COLUMN lease_until",
			"ALTER TABLE telegram_notification_outbox DROP COLUMN lease_owner", "ALTER TABLE telegram_notification_outbox DROP COLUMN lease_token", "ALTER TABLE telegram_notification_outbox DROP COLUMN lease_until",
		}},
		{5, []string{"DROP TABLE login_rate_limits"}},
		{4, []string{"DROP TABLE telegram_notification_outbox", "DROP TABLE telegram_notification_settings"}},
		{3, []string{"DROP TABLE registration_invites"}},
		{2, []string{"DROP TABLE oauth_identities", "DROP TABLE oauth_login_states", "DROP TABLE oauth_registration_challenges"}},
	}
	if from < 10 && cfg.DBDriver == databaseDriverMySQL {
		// Before V10 the sessions FK was backed by an implicit index. MySQL discards
		// that one once V10 adds idx_sessions_user, so restore a supporting index
		// before dropping it; assertExternalSchemaUpgradeMatches removes it again.
		if _, err := db.ExecContext(ctx, "DROP INDEX idx_sessions_user_fixture ON sessions"); err != nil && !isMySQLMissingIndex(err) {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "CREATE INDEX idx_sessions_user_fixture ON sessions(user_id)"); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range steps {
		if step.version <= from {
			break
		}
		for _, statement := range step.statements {
			if _, err := db.ExecContext(ctx, statement); err != nil {
				t.Fatalf("prepare V%d: %s: %v", from, statement, err)
			}
		}
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version>?", from); err != nil {
		t.Fatal(err)
	}
}

// assertExternalSchemaUpgradeMatches starts the application on the prepared
// database and requires the upgraded schema to equal the fresh one.
func assertExternalSchemaUpgradeMatches(t *testing.T, cfg Config, dataDir string, fresh []string) {
	t.Helper()
	cfg.DataDir = dataDir
	upgraded, err := New(cfg, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err != nil {
		t.Fatalf("upgrade %s: %v", cfg.DBDriver, err)
	}
	defer upgraded.Close()
	if cfg.DBDriver == databaseDriverMySQL {
		if _, err := upgraded.db.ExecContext(t.Context(), "DROP INDEX idx_sessions_user_fixture ON sessions"); err != nil && !isMySQLMissingIndex(err) {
			t.Fatal(err)
		}
	}
	got := externalSchemaFingerprint(t, upgraded.db, cfg.DBDriver)
	if strings.Join(got, "\n") != strings.Join(fresh, "\n") {
		t.Fatalf("upgraded schema differs from a fresh one:\n%s", diffLines(got, fresh))
	}
}

func isMySQLMissingIndex(err error) bool {
	var mysqlErr *mysql.MySQLError
	return errors.As(err, &mysqlErr) && mysqlErr.Number == 1091
}

// externalSchemaFingerprint describes columns, indexes and migration markers
// without object names, which differ between CREATE TABLE and later ALTERs.
func externalSchemaFingerprint(t *testing.T, db *sql.DB, driver string) []string {
	t.Helper()
	queries := []string{
		`SELECT CONCAT('column ',table_name,'.',column_name,' ',data_type,' ',is_nullable,' ',COALESCE(column_default,'')) FROM information_schema.columns WHERE table_schema=current_schema()`,
		`SELECT CONCAT('index ',tablename,' ',regexp_replace(indexdef,'^CREATE (UNIQUE )?INDEX \S+ ON \S+ ','\1')) FROM pg_indexes WHERE schemaname=current_schema()`,
		`SELECT CONCAT('migration ',version,' ',name) FROM schema_migrations`,
	}
	if driver == databaseDriverMySQL {
		queries = []string{
			`SELECT CONCAT('column ',TABLE_NAME,'.',COLUMN_NAME,' ',COLUMN_TYPE,' ',IS_NULLABLE,' ',COALESCE(COLUMN_DEFAULT,''),' ',EXTRA) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA=DATABASE()`,
			`SELECT CONCAT('index ',TABLE_NAME,' ',IF(NON_UNIQUE=0,'UNIQUE ',''),GROUP_CONCAT(COLUMN_NAME ORDER BY SEQ_IN_INDEX)) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA=DATABASE() GROUP BY TABLE_NAME,INDEX_NAME,NON_UNIQUE`,
			`SELECT CONCAT('migration ',version,' ',name) FROM schema_migrations`,
		}
	}
	var out []string
	for _, query := range queries {
		rows, err := db.QueryContext(t.Context(), query)
		if err != nil {
			t.Fatalf("fingerprint schema: %v", err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			out = append(out, line)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	sort.Strings(out)
	return out
}

func diffLines(got, want []string) string {
	inGot := map[string]bool{}
	for _, line := range got {
		inGot[line] = true
	}
	inWant := map[string]bool{}
	for _, line := range want {
		inWant[line] = true
	}
	var b strings.Builder
	for _, line := range got {
		if !inWant[line] {
			b.WriteString("+ " + line + "\n")
		}
	}
	for _, line := range want {
		if !inGot[line] {
			b.WriteString("- " + line + "\n")
		}
	}
	return b.String()
}

func assertExternalMailboxPushContract(t *testing.T, a *App) {
	t.Helper()
	ctx := t.Context()
	now := a.now().UTC().Format(time.RFC3339Nano)
	var domainID string
	if err := a.db.QueryRowContext(ctx, "SELECT id FROM domains WHERE name=?", "contract.test").Scan(&domainID); err != nil {
		t.Fatal(err)
	}
	for _, deleted := range []string{"mailbox", "sender", "recipient"} {
		t.Run("mailbox push cascade "+deleted, func(t *testing.T) {
			sender, recipient, mailbox := newID("usr"), newID("usr"), newID("mbx")
			for _, id := range []string{sender, recipient} {
				if _, err := a.db.ExecContext(ctx, `INSERT INTO users(id,email,display_name,role,password_hash,created_at,updated_at) VALUES(?,?,?,'user','unused',?,?)`, id, id+"@contract.test", "Push Contract", now, now); err != nil {
					t.Fatal(err)
				}
				defer a.db.ExecContext(ctx, "DELETE FROM users WHERE id=?", id)
			}
			if _, err := a.db.ExecContext(ctx, `INSERT INTO mailboxes(id,user_id,domain_id,local_part,address,display_name,password_hash,quota_mb,status,created_at,updated_at) VALUES(?,?,?,?,?,?,'unused',1,'active',?,?)`, mailbox, sender, domainID, mailbox, mailbox+"@contract.test", "Push Contract", now, now); err != nil {
				t.Fatal(err)
			}
			insert := func(id, status string) error {
				_, err := a.db.ExecContext(ctx, `INSERT INTO mailbox_push_requests(id,mailbox_id,from_user_id,to_user_id,status,expires_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`, id, mailbox, sender, recipient, status, now, now, now)
				return err
			}
			first := newID("push")
			if err := insert(first, "pending"); err != nil {
				t.Fatalf("insert mailbox push: %v", err)
			}
			if err := insert(newID("push"), "pending"); !isUniqueViolation(err) {
				t.Fatalf("second pending push: %v, want unique violation", err)
			}
			if _, err := a.db.ExecContext(ctx, "UPDATE mailbox_push_requests SET status='accepted' WHERE id=?", first); err != nil {
				t.Fatal(err)
			}
			if err := insert(newID("push"), "accepted"); err != nil {
				t.Fatalf("multiple resolved pushes must be allowed: %v", err)
			}
			if err := insert(newID("push"), "pending"); err != nil {
				t.Fatalf("resolved push must release pending slot: %v", err)
			}
			table, id := "users", sender
			if deleted == "recipient" {
				id = recipient
			} else if deleted == "mailbox" {
				table, id = "mailboxes", mailbox
			}
			if _, err := a.db.ExecContext(ctx, "DELETE FROM "+table+" WHERE id=?", id); err != nil {
				t.Fatal(err)
			}
			var count int
			if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mailbox_push_requests WHERE mailbox_id=?", mailbox).Scan(&count); err != nil || count != 0 {
				t.Fatalf("push cascade via %s: count=%d err=%v", deleted, count, err)
			}
		})
	}
}

func assertUpgradedInviteDefaults(t *testing.T, a *App) {
	t.Helper()
	ctx := t.Context()
	var groups string
	var maxUses, used int
	if err := a.db.QueryRowContext(ctx, "SELECT permission_group_ids_json,max_uses,used_count FROM registration_invites WHERE code=?", "CONTRACT-CODE").Scan(&groups, &maxUses, &used); err != nil {
		t.Fatal(err)
	}
	if groups != "[]" || maxUses != 2 || used != 0 {
		t.Fatalf("upgraded invite groups=%q maxUses=%d used=%d", groups, maxUses, used)
	}
	now := a.now().UTC().Format(time.RFC3339Nano)
	id := newID("inv")
	if _, err := a.db.ExecContext(ctx, "INSERT INTO registration_invites(id,code,max_uses,created_at,updated_at) VALUES(?,?,1,?,?)", id, id, now, now); err != nil {
		t.Fatalf("insert using upgraded default: %v", err)
	}
	defer a.db.ExecContext(ctx, "DELETE FROM registration_invites WHERE id=?", id)
	if err := a.db.QueryRowContext(ctx, "SELECT permission_group_ids_json FROM registration_invites WHERE id=?", id).Scan(&groups); err != nil {
		t.Fatal(err)
	}
	if groups != "[]" {
		t.Fatalf("new invite default=%q, want []", groups)
	}
}

func assertPostgresConcurrentMailboxDailyQuota(t *testing.T, a *App, commitFirst bool) {
	t.Helper()
	assertPostgresConcurrentMailboxQuota(t, a, commitFirst, true)
}

func assertPostgresConcurrentMailboxQuota(t *testing.T, a *App, commitFirst, daily bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	userID := newID("usr")
	now := a.now().UTC().Format(time.RFC3339Nano)
	if _, err := a.db.ExecContext(ctx, "INSERT INTO users(id,email,display_name,role,password_hash,created_at,updated_at) VALUES(?,?,?,'user','unused',?,?)", userID, userID+"@contract.test", "Quota Contract", now, now); err != nil {
		t.Fatal(err)
	}
	defer a.db.ExecContext(ctx, "DELETE FROM users WHERE id=?", userID)
	var domainID string
	if err := a.db.QueryRowContext(ctx, "SELECT id FROM domains WHERE name=?", "contract.test").Scan(&domainID); err != nil {
		t.Fatal(err)
	}
	user := &User{ID: userID, Limits: PermissionLimits{MaxMailboxes: 10, MaxMailboxesPerDay: 1}}
	limitError := errMailboxDailyLimitReached
	if !daily {
		user.Limits = PermissionLimits{MaxMailboxes: 1}
		limitError = errMailboxCountLimitReached
	}
	first, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback()
	if _, err := a.createMailboxWithPasswordHashTx(ctx, first, userID, domainID, userID+"-a", "First", "unused", 1024, "active", user); err != nil {
		t.Fatal(err)
	}
	second, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Rollback()
	var pid int
	if err := second.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := a.createMailboxWithPasswordHashTx(ctx, second, userID, domainID, userID+"-b", "Second", "unused", 1024, "active", user)
		if err == nil {
			err = second.Commit()
		} else {
			_ = second.Rollback()
		}
		done <- err
	}()
	// Observe a real lock wait instead of sleeping and hoping both requests overlap.
	for {
		var waiting bool
		if err := a.db.QueryRowContext(ctx, "SELECT COALESCE(wait_event_type='Lock',false) FROM pg_stat_activity WHERE pid=?", pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("second creation completed before first committed: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	if commitFirst {
		err = first.Commit()
	} else {
		err = first.Rollback()
	}
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if commitFirst && !errors.Is(err, limitError) {
			t.Errorf("second creation error=%v, want %v", err, limitError)
		} else if !commitFirst && err != nil {
			t.Errorf("second creation after rollback: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var total, events, mailboxes int
	if err := a.db.QueryRowContext(ctx, "SELECT mailboxes_created_total FROM users WHERE id=?", userID).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mailbox_creation_events WHERE user_id=?", userID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := a.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM mailboxes WHERE user_id=?", userID).Scan(&mailboxes); err != nil {
		t.Fatal(err)
	}
	if total != 1 || events != 1 || mailboxes != 1 {
		t.Errorf("limit=1: total=%d events=%d mailboxes=%d", total, events, mailboxes)
	}
}

func assertMailboxCountQuotaContract(t *testing.T, a *App) {
	t.Helper()
	ctx := t.Context()
	userID := newID("usr")
	now := a.now().UTC().Format(time.RFC3339Nano)
	if _, err := a.db.ExecContext(ctx, `INSERT INTO users(id,email,display_name,role,password_hash,mailboxes_created_total,created_at,updated_at)
		VALUES(?,?,?,'user','unused',50,?,?)`, userID, userID+"@contract.test", "Synthetic Quota", now, now); err != nil {
		t.Fatal(err)
	}
	defer a.db.ExecContext(ctx, `DELETE FROM users WHERE id=?`, userID)
	var domainID string
	if err := a.db.QueryRowContext(ctx, `SELECT id FROM domains WHERE name=?`, "contract.test").Scan(&domainID); err != nil {
		t.Fatal(err)
	}
	user := &User{ID: userID, Limits: PermissionLimits{MaxMailboxes: 1}}
	id, err := a.createMailboxWithPasswordHash(ctx, userID, domainID, userID+"-one", "Synthetic", "unused", 1024, "disabled", user)
	if err != nil {
		t.Fatalf("historical counter must not consume current allowance: %v", err)
	}
	if _, err := a.createMailboxWithPasswordHash(ctx, userID, domainID, userID+"-blocked", "Synthetic", "unused", 1024, "active", user); !errors.Is(err, errMailboxCountLimitReached) {
		t.Fatalf("disabled mailbox must consume allowance: %v", err)
	}
	if _, err := a.db.ExecContext(ctx, `DELETE FROM mailboxes WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := a.createMailboxWithPasswordHash(ctx, userID, domainID, userID+"-replacement", "Synthetic", "unused", 1024, "active", user); err != nil {
		t.Fatalf("deletion must release allowance: %v", err)
	}
	if err := a.attachMailboxQuotaCounters(ctx, user); err != nil {
		t.Fatal(err)
	}
	if user.MailboxCount != 1 || user.MailboxesCreatedTotal != 52 {
		t.Fatalf("current=%d total=%d, want 1/52", user.MailboxCount, user.MailboxesCreatedTotal)
	}
}

func TestSQLiteExternalMailV13Contract(t *testing.T) {
	a := newTestApp(t)
	stopTestWorkers(a)
	assertExternalMailV13Contract(t, a)
}

func assertExternalMailV13Contract(t *testing.T, a *App) {
	t.Helper()
	ctx := t.Context()
	mb, err := a.mailboxByAddress(ctx, a.cfg.AdminEmail)
	if err != nil {
		t.Fatal(err)
	}
	id, now := newID("ximap"), a.now().UTC().Format(time.RFC3339Nano)
	if _, err := a.db.ExecContext(ctx, `INSERT INTO external_imap_accounts(id,user_id,mailbox_id,name,host,port,tls_mode,username,password_ciphertext,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, id, mb.UserID, mb.ID, "V13 synthetic", "imap.example.test", 993, "tls", "person@example.test", "synthetic", now, now); err != nil {
		t.Fatal(err)
	}
	account, err := a.externalIMAPAccountForUser(ctx, mb.UserID, id)
	if err != nil || account.AuthStatus != "ok" || account.ProviderPreset != "custom" || account.OAuthSubject != "" || account.OAuthGeneration != 0 {
		t.Fatal("V13 account defaults", err)
	}
	var smtpHost, smtpTLS, smtpUser, smtpCipher, sentMode string
	var smtpPort, sendEnabled int
	if err := a.db.QueryRowContext(ctx, `SELECT smtp_host,smtp_port,smtp_tls_mode,smtp_username,smtp_password_ciphertext,send_enabled,sent_copy_mode FROM external_imap_accounts WHERE id=?`, id).Scan(&smtpHost, &smtpPort, &smtpTLS, &smtpUser, &smtpCipher, &sendEnabled, &sentMode); err != nil || smtpHost != "" || smtpPort != 0 || smtpTLS != "" || smtpUser != "" || smtpCipher != "" || sendEnabled != 0 || sentMode != "server" {
		t.Fatal("V13 reserved SMTP defaults", err)
	}
	queueID := newID("snd")
	if _, err := a.db.ExecContext(ctx, `INSERT INTO send_queue(id,user_id,mailbox_id,source,mail_from,header_from,recipients_json,mime_base64,next_attempt_at,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, queueID, mb.UserID, mb.ID, "contract", mb.Address, mb.Address, "[]", "", now, now, now); err != nil {
		t.Fatal(err)
	}
	var route, sentStatus, queueSubject string
	var copyAttempts int
	var externalID sql.NullString
	if err := a.db.QueryRowContext(ctx, `SELECT route,external_account_id,sent_copy_status,subject,sent_copy_attempt_count FROM send_queue WHERE id=?`, queueID).Scan(&route, &externalID, &sentStatus, &queueSubject, &copyAttempts); err != nil || route != "relay" || externalID.Valid || sentStatus != "none" || queueSubject != "" || copyAttempts != 0 {
		t.Fatal("V13 route defaults", err)
	}
	if _, err := a.db.ExecContext(ctx, `UPDATE send_queue SET route='external',external_account_id=? WHERE id=?`, id, queueID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, `DELETE FROM external_imap_accounts WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err := a.db.QueryRowContext(ctx, `SELECT external_account_id FROM send_queue WHERE id=?`, queueID).Scan(&externalID); err != nil || !externalID.Valid || externalID.String != id {
		t.Fatal("deleted account erased queue route identity", err)
	}
	if _, err := a.db.ExecContext(ctx, `DELETE FROM send_queue WHERE id=?`, queueID); err != nil {
		t.Fatal(err)
	}
	// Check state PK, one-time consumption and owner cascade using a dedicated user.
	userID, stateHash := newID("usr"), hashToken(randomToken())
	if _, err := a.db.ExecContext(ctx, `INSERT INTO users(id,email,display_name,role,password_hash,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`, userID, userID+"@example.test", "Synthetic", "user", "unused", now, now); err != nil {
		t.Fatal(err)
	}
	insert := `INSERT INTO external_mail_oauth_states(token_hash,user_id,binding_hash,provider,account_id,mailbox_id,payload_ciphertext,expires_at,created_at) VALUES(?,?,?,?,?,?,?,?,?)`
	args := []any{stateHash, userID, "synthetic-binding-hash", "gmail", nil, "synthetic-mailbox", "synthetic-ciphertext", a.now().Add(time.Minute).UTC().Format(time.RFC3339Nano), now}
	if _, err := a.db.ExecContext(ctx, insert, args...); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.ExecContext(ctx, insert, args...); !isUniqueViolation(err) {
		t.Fatal("state PK not enforced", err)
	}
	for _, want := range []int64{1, 0} {
		result, err := a.db.ExecContext(ctx, `UPDATE external_mail_oauth_states SET used_at=? WHERE token_hash=? AND used_at IS NULL AND expires_at>?`, now, stateHash, now)
		if err != nil {
			t.Fatal(err)
		}
		if n, err := result.RowsAffected(); err != nil || n != want {
			t.Fatal("non-atomic state consumption", n, err)
		}
	}
	if _, err := a.db.ExecContext(ctx, `DELETE FROM users WHERE id=?`, userID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM external_mail_oauth_states WHERE token_hash=?`, stateHash).Scan(&count); err != nil || count != 0 {
		t.Fatal("state owner cascade", err)
	}
}

func TestSQLiteExternalSMTPContract(t *testing.T) {
	assertExternalSMTPDatabaseContract(t, newTestApp(t))
}

// Exercise PR2 statements against each real dialect, including routed claims,
// sent-copy leases/counters, the admin UNION, resolve CAS and account deletion.
func assertExternalSMTPDatabaseContract(t *testing.T, a *App) {
	t.Helper()
	f := newExternalSMTPFixtureForApp(t, a)
	backend := &externalSMTPTestServer{}
	host, port := startExternalSMTPTestServer(t, a, backend, "tls")
	account := f.create(t, host, port, "tls", "append")
	client := &externalSentCopyTestClient{folders: []externalIMAPRemoteFolder{{Name: "Sent"}}}
	previousFactory := a.externalIMAP
	a.externalIMAP = externalSentCopyTestFactory{client}
	defer func() { a.externalIMAP = previousFactory }()
	id := f.enqueue(t)
	if err := a.processDueSendQueue(t.Context()); err != nil {
		t.Fatal(err)
	}
	status, _, copyStatus, _, _ := f.state(t, id)
	if status != "delivered" || copyStatus != "done" || client.appends != 1 || backend.deliveries.Load() != 1 {
		t.Fatalf("contract SMTP=%s copy=%s appends=%d", status, copyStatus, client.appends)
	}
	assertExternalQueueMIME(t, f, id, false)
	for _, action := range []string{"delivered", "retry"} {
		queueID := f.enqueue(t)
		if _, err := a.db.Exec(`UPDATE send_queue SET status='unconfirmed' WHERE id=?`, queueID); err != nil {
			t.Fatal(err)
		}
		if res := f.request(t, "GET", "/admin?queueType=send&status=unconfirmed", nil, nil); res.Code != 200 || !strings.Contains(res.Body.String(), `"route":"external"`) {
			t.Fatalf("admin contract %d %s", res.Code, res.Body.String())
		}
		if res := f.request(t, "POST", "/accounts/"+account.ID+"/sends/"+queueID+"/resolve", map[string]any{"action": action}, nil); res.Code != 200 {
			t.Fatalf("resolve %d %s", res.Code, res.Body.String())
		}
	}
	if res := f.request(t, "GET", "/accounts/"+account.ID+"/sends?limit=20", nil, nil); res.Code != 200 {
		t.Fatalf("records %d %s", res.Code, res.Body.String())
	}
	// Claim and expire an external lease to verify conservative crash recovery.
	staleID := f.enqueue(t)
	if _, err := a.claimSendQueueItem(t.Context(), staleID); err != nil {
		t.Fatal(err)
	}
	old := a.now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	if _, err := a.db.Exec(`UPDATE send_queue SET lease_until=?,updated_at=? WHERE id=?`, old, old, staleID); err != nil {
		t.Fatal(err)
	}
	if err := a.recoverStaleSendQueueItems(t.Context()); err != nil {
		t.Fatal(err)
	}
	status, _, _, _, _ = f.state(t, staleID)
	if status != "unconfirmed" {
		t.Fatal("stale external send retried")
	}
	// Execute the scheduled payload and creator-authorization queries on this dialect.
	scheduled := f.request(t, "POST", "/schedule", map[string]any{"externalAccountId": account.ID, "mailboxId": f.mb.ID, "to": []string{"recipient@example.test"}, "sendAt": a.now().UTC().Add(time.Hour).Format(time.RFC3339Nano)}, nil)
	if scheduled.Code != 201 {
		t.Fatalf("schedule contract %d %s", scheduled.Code, scheduled.Body.String())
	}
	var scheduledItem ScheduledSend
	if err := json.Unmarshal(scheduled.Body.Bytes(), &scheduledItem); err != nil {
		t.Fatal(err)
	}
	var payload string
	if err := a.db.QueryRow(`SELECT payload_json FROM scheduled_sends WHERE id=?`, scheduledItem.ID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`UPDATE external_imap_accounts SET enabled=0 WHERE id=?`, account.ID); err != nil {
		t.Fatal(err)
	}
	a.processScheduledSend(t.Context(), scheduledItem.ID, f.mb.ID, "", payload)
	var scheduledStatus string
	if err := a.db.QueryRow(`SELECT status FROM scheduled_sends WHERE id=?`, scheduledItem.ID).Scan(&scheduledStatus); err != nil || scheduledStatus != "failed" {
		t.Fatal("scheduled sender was not rechecked", err)
	}
	if _, err := a.db.Exec(`UPDATE external_imap_accounts SET enabled=1 WHERE id=?`, account.ID); err != nil {
		t.Fatal(err)
	}

	queued := f.enqueue(t)
	if res := f.request(t, "DELETE", "/accounts/"+account.ID, nil, nil); res.Code != 200 {
		t.Fatalf("delete %d %s", res.Code, res.Body.String())
	}
	status, code, _, attempt, max := f.state(t, queued)
	if status != "failed" || code != "external account removed" || attempt != max {
		t.Fatalf("deleted account %s %s", status, code)
	}
	if res := f.request(t, "POST", "/admin/send/"+queued+"/retry", nil, nil); res.Code != 409 {
		t.Fatalf("retry %d %s", res.Code, res.Body.String())
	}
	if err := a.processDueSendQueue(t.Context()); err != nil {
		t.Fatal(err)
	}
	status, code, _, attempt, max = f.state(t, queued)
	if status != "failed" || code != "external account removed" || attempt != max {
		t.Fatalf("missing account route %s %s", status, code)
	}
	oauth := newExternalMailOAuthFixtureForApp(t, a)
	for _, provider := range []string{"gmail", "outlook"} {
		connected := connectExternalSMTPProvider(t, oauth, provider)
		defer a.db.Exec(`DELETE FROM external_imap_accounts WHERE id=?`, connected.ID)
		endpoint, port, mode := externalOAuthSMTPEndpoint(provider)
		if connected.SMTPHost != endpoint || connected.SMTPPort != port || connected.SMTPTLSMode != mode {
			t.Fatal("OAuth SMTP defaults missing")
		}
		if provider == "gmail" {
			state, cookie := oauth.start(t, map[string]any{"accountId": connected.ID})
			oauth.callback(t, state, cookie, "", "reauthorized")
			reauthorized, err := a.externalIMAPAccountForUser(t.Context(), oauth.user.ID, connected.ID)
			if err != nil || reauthorized.SMTPHost != endpoint || reauthorized.OAuthGeneration != connected.OAuthGeneration+1 {
				t.Fatal("OAuth reauthorization SMTP contract", err)
			}
		}
	}
}

// assertConcurrentFolderIMAPCounters allocates UIDs and ModSeqs on one folder from
// many goroutines at once, both inside caller transactions and on the bare pool,
// and requires every value to be unique. Reading the counters before updating them
// handed the same UID to most of the callers on PostgreSQL and MySQL.
func assertConcurrentFolderIMAPCounters(t *testing.T, a *App) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var mailboxID string
	if err := a.db.QueryRowContext(ctx, "SELECT id FROM mailboxes ORDER BY created_at LIMIT 1").Scan(&mailboxID); err != nil {
		t.Fatal(err)
	}
	folderID := newID("fld")
	now := a.now().UTC().Format(time.RFC3339Nano)
	if _, err := a.db.ExecContext(ctx, "INSERT INTO folders(id,mailbox_id,name,role,uid_validity,uid_next,highest_modseq,created_at) VALUES(?,?,?,'custom',1,1,1,?)", folderID, mailboxID, "Counter "+folderID, now); err != nil {
		t.Fatal(err)
	}
	defer a.db.ExecContext(context.Background(), "DELETE FROM folders WHERE id=?", folderID)

	const workers = 24
	type result struct {
		uid, modSeq int64
		err         error
	}
	results := make(chan result, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			switch i % 3 {
			case 0:
				meta, err := a.nextIMAPMetadata(ctx, a.db, folderID)
				results <- result{uid: meta.UID, modSeq: meta.ModSeq, err: err}
			case 1:
				tx, err := a.db.BeginTx(ctx, nil)
				if err != nil {
					results <- result{err: err}
					return
				}
				defer tx.Rollback()
				meta, err := a.nextIMAPMetadata(ctx, tx, folderID)
				if err == nil {
					err = tx.Commit()
				}
				results <- result{uid: meta.UID, modSeq: meta.ModSeq, err: err}
			default:
				modSeq, err := a.bumpFolderModSeq(ctx, folderID)
				results <- result{modSeq: modSeq, err: err}
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	uids := map[int64]bool{}
	modSeqs := map[int64]bool{}
	for r := range results {
		if r.err != nil {
			t.Fatalf("allocate folder counters: %v", r.err)
		}
		if r.modSeq <= 1 || modSeqs[r.modSeq] {
			t.Fatalf("modseq %d is not a fresh value; seen %v", r.modSeq, modSeqs)
		}
		modSeqs[r.modSeq] = true
		if r.uid == 0 {
			continue
		}
		if uids[r.uid] {
			t.Fatalf("uid %d allocated twice; seen %v", r.uid, uids)
		}
		uids[r.uid] = true
	}
	allocations := workers * 2 / 3
	for uid := int64(1); uid <= int64(allocations); uid++ {
		if !uids[uid] {
			t.Fatalf("uid %d missing from %v", uid, uids)
		}
	}
	var uidNext, highest int64
	if err := a.db.QueryRowContext(ctx, "SELECT uid_next,highest_modseq FROM folders WHERE id=?", folderID).Scan(&uidNext, &highest); err != nil {
		t.Fatal(err)
	}
	if uidNext != int64(allocations)+1 || highest != int64(workers)+1 {
		t.Fatalf("folder counters = uid_next %d, highest_modseq %d; want %d, %d", uidNext, highest, allocations+1, workers+1)
	}
}
