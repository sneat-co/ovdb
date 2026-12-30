package save4ovdb

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"
)

func TestSpaceFolderAndFilePath(t *testing.T) {
	folder, err := SpaceFolder("family1")
	if err != nil {
		t.Fatalf("SpaceFolder(family1): %v", err)
	}
	if folder != "sneat/spaces/family1" {
		t.Fatalf("SpaceFolder(family1) = %q, want sneat/spaces/family1", folder)
	}

	cases := []struct {
		spaceID    string
		recordPath string
		wantPath   string
		wantOK     bool
	}{
		{"family1", "", "sneat/spaces/family1/space.yaml", true},
		{"family1", "ext/contactus/contacts/c1", "sneat/spaces/family1/contactus/contacts/c1.yaml", true},
		{"family1", "contactus/contacts/c1", "sneat/spaces/family1/contactus/contacts/c1.yaml", true},
		{"family1", "ext/calendarius/happenings/h1", "sneat/spaces/family1/calendarius/happenings/h1.yaml", true},
		{"family1", "calendarius/happenings/h1", "sneat/spaces/family1/calendarius/happenings/h1.yaml", true},
		{"family1", "ext/calendarius/days/2026-12-30", "sneat/spaces/family1/calendarius/days/2026-12-30.yaml", true},
		{"family1", "calendarius/days/2026-12-30", "sneat/spaces/family1/calendarius/days/2026-12-30.yaml", true},
		{"family1", "ext/assetus/assets/a1", "sneat/spaces/family1/assetus/assets/a1.yaml", true},
		{"family1", "assetus/assets/a1", "sneat/spaces/family1/assetus/assets/a1.yaml", true},
		{"family1", "ext/listus/lists/buy!groceries", "sneat/spaces/family1/listus/lists/buy!groceries.yaml", true},
		{"family1", "listus/lists/buy!groceries", "sneat/spaces/family1/listus/lists/buy!groceries.yaml", true},
		{"spot~acme-gym", "ext/calendarius/happenings/ev1", "sneat/spaces/spot~acme-gym/calendarius/happenings/ev1.yaml", true},
		// Unsupported kinds and subcollections
		{"family1", "ext/ovdb/grants/github", "", false},
		{"family1", "ext/invitus/invites/inv1", "", false},
		{"family1", "ext/budgetus/budgets/b1", "", false},
		{"family1", "ext/debtus/debts/d1", "", false},
		{"family1", "ext/contactus", "", false},
		{"family1", "ext/calendarius/happenings/h1/priceRevisions/1", "", false},
		{"family1", "ext/assetus/assets/a1/history/h1", "", false},
		{"family1", "unknown/things/x", "", false},
		// Hostile IDs
		{"", "", "", false},
		{"../evil", "", "", false},
		{"family1", "listus/lists/..hidden", "", false},
		{"family1", "listus/lists/.hidden", "", false},
		{"family1", "listus/lists/bad\\id", "", false},
		{"family1", "listus/lists/", "", false},
	}

	for _, tc := range cases {
		gotPath, gotOK := FilePath(tc.spaceID, tc.recordPath)
		if gotOK != tc.wantOK || gotPath != tc.wantPath {
			t.Errorf("FilePath(%q, %q) = (%q, %v), want (%q, %v)",
				tc.spaceID, tc.recordPath, gotPath, gotOK, tc.wantPath, tc.wantOK)
		}
	}
}

func TestHostileAndCaseSensitiveIDs(t *testing.T) {
	hostile := []string{
		"",
		".",
		"..",
		"a..b",
		"../etc",
		"a/b",
		"a\\b",
		".git",
		"bad\x00id",
		"bad\nid",
		"bad\x7fid",
		"bad\u0085id",
		string([]byte{0xff, 0xfe}),
	}
	for _, id := range hostile {
		if _, err := SpaceFolder(id); err == nil {
			t.Errorf("SpaceFolder(%q) succeeded, want error", id)
		}
		if _, _, err := RecordFile(id, "family", "", map[string]any{"type": "family"}); err == nil {
			t.Errorf("RecordFile with hostile spaceID %q succeeded, want error", id)
		}
		if !strings.Contains(id, "/") {
			if _, _, err := RecordFile("family1", "family", "ext/listus/lists/"+id, map[string]any{"title": "X"}); err == nil {
				t.Errorf("RecordFile with hostile record ID %q succeeded, want error", id)
			}
		}
	}

	// Case-insensitive filesystem collision freedom and reversibility.
	distinct := []string{
		"abc",
		"Abc",
		"ABC",
		"%41bc",
		"a%25b",
		"item.",
		"con",
		"CON",
		"nul.txt",
		"café",
		"a b:c",
	}
	seenFolded := make(map[string]string, len(distinct))
	for _, id := range distinct {
		p, ok := FilePath("family1", "ext/listus/lists/"+id)
		if !ok {
			t.Fatalf("FilePath(%q) returned false", id)
		}
		if strings.Contains(p, "..") || strings.Contains(p, "\\") {
			t.Fatalf("FilePath(%q) = %q contains unsafe path chars", id, p)
		}
		folded := strings.ToLower(p)
		if prev, dup := seenFolded[folded]; dup {
			t.Fatalf("case-insensitive collision between %q and %q -> %q", prev, id, p)
		}
		seenFolded[folded] = id

		// Check reversibility of the encoded segment.
		base := strings.TrimPrefix(p, "sneat/spaces/family1/listus/lists/")
		base = strings.TrimSuffix(base, ".yaml")
		decoded, err := decodePercentTest(base)
		if err != nil {
			t.Fatalf("decodePercentTest(%q) for %q: %v", base, id, err)
		}
		if decoded != id {
			t.Fatalf("round-trip mismatch: %q -> %q -> %q", id, base, decoded)
		}
	}
}

func decodePercentTest(s string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' {
			hi := fromHexTest(s[i+1])
			lo := fromHexTest(s[i+2])
			b.WriteByte(hi<<4 | lo)
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String(), nil
}

func fromHexTest(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	default:
		return c - 'a' + 10
	}
}

func TestRecordFile_Space(t *testing.T) {
	data := map[string]any{
		"type":           "family",
		"title":          "Smith Family",
		"status":         "active",
		"userIDs":        []any{"PRIVATE_USER_1", "PRIVATE_USER_2"},
		"createdBy":      "PRIVATE_CREATOR",
		"updatedBy":      "PRIVATE_UPDATER",
		"lifecycleEpoch": "PRIVATE_EPOCH",
		"inviteGate":     "PRIVATE_GATE",
		"publicSlug":     map[string]any{"slug": "PRIVATE_SLUG"},
		"metrics":        []any{map[string]any{"title": "PRIVATE_METRIC"}},
	}

	got, ok, err := RecordFile("family1", "family", "", data)
	if err != nil {
		t.Fatalf("RecordFile(space): %v", err)
	}
	if !ok {
		t.Fatal("RecordFile(space) returned false")
	}
	if got.Path != "sneat/spaces/family1/space.yaml" {
		t.Fatalf("Path = %q", got.Path)
	}
	want := "type: family\ntitle: Smith Family\n"
	if string(got.Content) != want {
		t.Fatalf("Content:\n%s\nwant:\n%s", got.Content, want)
	}
	assertNoPrivate(t, got.Content, "PRIVATE_USER_1", "PRIVATE_USER_2", "PRIVATE_CREATOR", "PRIVATE_UPDATER", "PRIVATE_EPOCH", "PRIVATE_GATE", "PRIVATE_SLUG", "PRIVATE_METRIC")
}

func TestRecordFile_Contact(t *testing.T) {
	data := map[string]any{
		"type":                 "person",
		"status":               "active",
		"title":                "Ada Lovelace",
		"shortTitle":           "PRIVATE_SHORT",
		"userID":               "PRIVATE_UID_123",
		"joined":               true,
		"vatNumber":            "PRIVATE_VAT_999",
		"activeInvitesCount":   3,
		"invites":              map[string]any{"inv1": map[string]any{"email": "PRIVATE_INVITE"}},
		"membershipGeneration": "PRIVATE_MEM_GEN",
		"bindingGeneration":    "PRIVATE_BIND_GEN",
		"accounts":             map[string]any{"google": "PRIVATE_GOOGLE_ACCT"},
		"avatars":              []any{map[string]any{"url": "PRIVATE_AVATAR"}},
		"avatar":               map[string]any{"url": "PRIVATE_AVATAR2"},
		"avatarMedia":          map[string]any{"id": "PRIVATE_MEDIA"},
		"groupIDs":             []any{"PRIVATE_GROUP"},
		"createdBy":            "PRIVATE_CREATOR",
		"updatedBy":            "PRIVATE_UPDATER",
		"names": map[string]any{
			"firstName":  "Ada",
			"middleName": "Augusta",
			"lastName":   "Lovelace",
			"fullName":   "Ada Augusta Lovelace",
			"nickName":   "Ada",
			"userName":   "PRIVATE_HANDLE",
			"screenName": "PRIVATE_SCREEN",
		},
		"gender":    "female",
		"ageGroup":  "adult",
		"species":   "human",
		"dob":       "1815-12-10",
		"countryID": "GB",
		"timezone": map[string]any{
			"iana":          "Europe/London",
			"offsetMinutes": 60,
			"extraSecret":   "PRIVATE_TZ",
		},
		"address": map[string]any{
			"countryID": "GB",
			"zipCode":   "SW1A 1AA",
			"state":     "London",
			"city":      "London",
			"lines":     "12 St James's Square",
			"secret":    "PRIVATE_ADDR_EXTRA",
		},
		"phones": map[string]any{
			"+442079460958": map[string]any{
				"type":         "mobile",
				"title":        "Mobile",
				"original":     "+44 20 7946 0958",
				"isPrimary":    true,
				"note":         "Main phone",
				"tags":         []any{"home"},
				"authProvider": "PRIVATE_AUTH_PHONE",
				"createdBy":    "PRIVATE_PHONE_CREATOR",
				"verified":     true,
			},
		},
		"emails": map[string]any{
			"ada@example.com": map[string]any{
				"type":         "work",
				"title":        "Work",
				"original":     "Ada@Example.com",
				"isPrimary":    true,
				"note":         "Primary email",
				"tags":         []any{"work"},
				"authProvider": "PRIVATE_AUTH_EMAIL",
				"createdBy":    "PRIVATE_EMAIL_CREATOR",
				"IsVerified":   true,
			},
		},
		"roles":      []any{"member", "parent"},
		"tags":       []any{"family"},
		"parentID":   "c_parent",
		"relatedAs":  "mother",
		"relatedIDs": []any{"*", "m=contactus"},
		"related": map[string]any{
			"assetus": map[string]any{
				"assets": map[string]any{
					"a_private_safe": map[string]any{
						"associated": true,
						"note":       "PRIVATE_ASSET_LINK",
					},
				},
			},
			"contactus": map[string]any{
				"contacts": map[string]any{
					"c_child": map[string]any{
						"associated": true,
						"note":       "Daughter",
						"rolesOfItem": map[string]any{
							"child": map[string]any{
								"created": map[string]any{
									"at": "2026-01-01T00:00:00Z",
									"by": "PRIVATE_REL_UID",
								},
							},
						},
						"rolesToItem": map[string]any{
							"parent": map[string]any{
								"created": map[string]any{"by": "PRIVATE_REL_UID2"},
							},
						},
						"subPaths": map[string]any{
							"items/i1": map[string]any{
								"associated": true,
								"note":       "Sub-note",
								"rolesOfItem": map[string]any{
									"owner": map[string]any{"created": map[string]any{"by": "PRIVATE_SUB_UID"}},
								},
							},
						},
					},
				},
			},
		},
	}

	got, ok, err := RecordFile("family1", "family", "ext/contactus/contacts/c_ada", data)
	if err != nil {
		t.Fatalf("RecordFile(contact): %v", err)
	}
	if !ok {
		t.Fatal("RecordFile(contact) returned false")
	}
	if got.Path != "sneat/spaces/family1/contactus/contacts/c_ada.yaml" {
		t.Fatalf("Path = %q", got.Path)
	}
	want := strings.Join([]string{
		"type: person",
		"status: active",
		"title: Ada Lovelace",
		"names:",
		"  firstName: Ada",
		"  middleName: Augusta",
		"  lastName: Lovelace",
		"  fullName: Ada Augusta Lovelace",
		"  nickName: Ada",
		"gender: female",
		"ageGroup: adult",
		"species: human",
		"dob: \"1815-12-10\"",
		"address:",
		"  countryID: GB",
		"  zipCode: SW1A 1AA",
		"  state: London",
		"  city: London",
		"  lines: 12 St James's Square",
		"phones:",
		"  \"+442079460958\":",
		"    type: mobile",
		"    title: Mobile",
		"    original: +44 20 7946 0958",
		"    isPrimary: true",
		"    note: Main phone",
		"    tags:",
		"      - home",
		"emails:",
		"  ada@example.com:",
		"    type: work",
		"    title: Work",
		"    original: Ada@Example.com",
		"    isPrimary: true",
		"    note: Primary email",
		"    tags:",
		"      - work",
		"countryID: GB",
		"timezone:",
		"  iana: Europe/London",
		"  offsetMinutes: 60",
		"roles:",
		"  - member",
		"  - parent",
		"tags:",
		"  - family",
		"parentID: c_parent",
		"relatedAs: mother",
		"related:",
		"  contactus:",
		"    contacts:",
		"      c_child:",
		"        associated: true",
		"        note: Daughter",
		"        rolesOfItem:",
		"          - child",
		"        rolesToItem:",
		"          - parent",
		"        subPaths:",
		"          items/i1:",
		"            associated: true",
		"            note: Sub-note",
		"            rolesOfItem:",
		"              - owner",
		"",
	}, "\n")
	if string(got.Content) != want {
		t.Fatalf("Content:\n%s\nwant:\n%s", got.Content, want)
	}
	assertNoPrivate(t, got.Content,
		"PRIVATE_SHORT", "PRIVATE_UID_123", "PRIVATE_VAT_999", "PRIVATE_INVITE",
		"PRIVATE_MEM_GEN", "PRIVATE_BIND_GEN", "PRIVATE_GOOGLE_ACCT",
		"PRIVATE_AVATAR", "PRIVATE_AVATAR2", "PRIVATE_MEDIA", "PRIVATE_GROUP",
		"PRIVATE_CREATOR", "PRIVATE_UPDATER", "PRIVATE_HANDLE", "PRIVATE_SCREEN",
		"PRIVATE_TZ", "PRIVATE_ADDR_EXTRA", "PRIVATE_AUTH_PHONE", "PRIVATE_PHONE_CREATOR",
		"PRIVATE_AUTH_EMAIL", "PRIVATE_EMAIL_CREATOR", "PRIVATE_REL_UID", "PRIVATE_REL_UID2", "PRIVATE_SUB_UID",
		"a_private_safe", "PRIVATE_ASSET_LINK", "assetus",
	)

	// In a personal Space, related asset links are kept.
	gotPersonal, ok, err := RecordFile("personal1", "personal", "ext/contactus/contacts/c_ada", data)
	if err != nil || !ok {
		t.Fatalf("RecordFile(personal contact) = (ok=%v, err=%v)", ok, err)
	}
	if !strings.Contains(string(gotPersonal.Content), "a_private_safe:") {
		t.Fatalf("personal contact missing assetus related link:\n%s", gotPersonal.Content)
	}
}

func TestRecordFile_EventAndParticipants(t *testing.T) {
	cet := time.FixedZone("CET", 3600)
	canceledAt := time.Date(2026, 12, 30, 11, 30, 0, 0, cet)
	deadline := time.Date(2026, 12, 29, 19, 0, 0, 0, cet)

	data := map[string]any{
		"type":                     "recurring",
		"kind":                     "activity",
		"status":                   "canceled",
		"title":                    "Piano Lesson",
		"summary":                  "Weekly practice",
		"description":              "Bring sheet music",
		"ext":                      map[string]any{"eventus": map[string]any{"secret": "PRIVATE_EXT"}},
		"participantsRequestIDs":   []any{"PRIVATE_REQ_1"},
		"createRequestFingerprint": "PRIVATE_FINGERPRINT",
		"sharedTo":                 map[string]any{"spaces": []any{"PRIVATE_SHARED"}},
		"userIDs":                  []any{"PRIVATE_UID"},
		"createdBy":                "PRIVATE_CREATOR",
		"version":                  int64(7),
		"priceRevision":            int64(2),
		"confirmationMode":         "manual",
		"levels":                   []any{"PRIVATE_LEVEL"},
		"relatedIDs":               []any{"*"},
		"participantIDs":           []any{"u_secret_user", "c_bob", "c_ada", "c_ada"},
		"dates":                    []any{"2026-12-30"},
		"dateMin":                  "2026-12-30",
		"dateMax":                  "2027-06-30",
		"tags":                     []any{"music"},
		"slots": map[string]any{
			"weekly": map[string]any{
				"repeats":           "weekly",
				"start":             map[string]any{"date": "2026-12-30", "time": "16:00"},
				"end":               map[string]any{"date": "2026-12-30", "time": "17:00"},
				"durationInMinutes": int64(60),
				"timeZone":          "Europe/Dublin",
				"utcOffset":         "+00:00",
				"endUTCOffset":      "+00:00",
				"weekdays":          []any{"we"},
				"weeks":             []any{int64(1), int64(3)},
				"locations": []any{
					map[string]any{"Type": "physical", "Title": "Music Room"},
					map[string]any{"type": "online", "title": "Zoom", "secret": "PRIVATE_LOC"},
				},
				"pricing": map[string]any{
					"perAsset":  map[string]any{"currency": "EUR", "value": int64(3000)},
					"perPerson": map[string]any{"currency": "EUR", "value": int64(1500)},
					"prepay":    "optional",
					"deadline":  deadline,
				},
				"related": map[string]any{
					"assetus": map[string]any{
						"assets": map[string]any{
							"a_piano": map[string]any{
								"associated": true,
								"rolesOfItem": map[string]any{
									"venue": map[string]any{"created": map[string]any{"by": "PRIVATE_SLOT_REL_UID"}},
								},
							},
						},
					},
				},
			},
		},
		"prices": []any{
			map[string]any{
				"id":              "p1",
				"term":            map[string]any{"unit": "hour", "length": 1},
				"amount":          map[string]any{"currency": "EUR", "value": int64(3000)},
				"expenseQuantity": 1,
			},
		},
		"related": map[string]any{
			"assetus": map[string]any{
				"assets": map[string]any{
					"a_event_asset": map[string]any{
						"associated": true,
					},
				},
			},
			"contactus": map[string]any{
				"contacts": map[string]any{
					"c_teacher": map[string]any{
						"associated": true,
						"rolesOfItem": map[string]any{
							"teacher": map[string]any{"created": map[string]any{"by": "PRIVATE_REL_UID"}},
						},
					},
				},
			},
		},
		"canceled": map[string]any{
			"at":     canceledAt,
			"by":     map[string]any{"uid": "PRIVATE_CANCEL_UID", "title": "PRIVATE_CANCEL_NAME"},
			"reason": "Holiday",
		},
		"adjustments": map[string]any{
			"slots": map[string]any{
				"weekly": map[string]any{
					"requestIDs":   []any{"PRIVATE_ADJ_REQ"},
					"reservations": []any{map[string]any{"leaseID": "PRIVATE_LEASE"}},
					"adjustment": map[string]any{
						"related": map[string]any{
							"assetus": map[string]any{
								"assets": map[string]any{
									"a_adj_asset": map[string]any{"associated": true},
								},
							},
						},
					},
					"canceled": map[string]any{
						"at":     "2026-12-30T11:30:00+01:00",
						"by":     map[string]any{"uid": "PRIVATE_ADJ_UID"},
						"reason": "Snow",
					},
				},
			},
		},
	}

	got, ok, err := RecordFile("family1", "family", "ext/calendarius/happenings/h1", data)
	if err != nil {
		t.Fatalf("RecordFile(event): %v", err)
	}
	if !ok {
		t.Fatal("RecordFile(event) returned false")
	}
	if got.Path != "sneat/spaces/family1/calendarius/happenings/h1.yaml" {
		t.Fatalf("Path = %q", got.Path)
	}
	// By default participantIDs are NOT written and are returned in ContactIDsToCheck.
	wantToCheck := []string{"c_ada", "c_bob", "u_secret_user"}
	if strings.Join(got.ContactIDsToCheck, ",") != strings.Join(wantToCheck, ",") {
		t.Fatalf("ContactIDsToCheck = %v, want %v", got.ContactIDsToCheck, wantToCheck)
	}
	assertNoPrivate(t, got.Content,
		"PRIVATE_EXT", "PRIVATE_REQ_1", "PRIVATE_FINGERPRINT", "PRIVATE_SHARED",
		"PRIVATE_UID", "PRIVATE_CREATOR", "PRIVATE_LEVEL", "PRIVATE_LOC",
		"PRIVATE_SLOT_REL_UID", "PRIVATE_REL_UID", "PRIVATE_CANCEL_UID", "PRIVATE_CANCEL_NAME",
		"PRIVATE_ADJ_REQ", "PRIVATE_LEASE", "PRIVATE_ADJ_UID",
		"u_secret_user", "c_ada", "c_bob",
		"a_piano", "a_event_asset", "a_adj_asset", "assetus",
	)

	wantDefault := strings.Join([]string{
		"type: recurring",
		"kind: activity",
		"status: canceled",
		"title: Piano Lesson",
		"summary: Weekly practice",
		"description: Bring sheet music",
		"slots:",
		"  weekly:",
		"    repeats: weekly",
		"    start:",
		"      date: \"2026-12-30\"",
		"      time: \"16:00\"",
		"    end:",
		"      date: \"2026-12-30\"",
		"      time: \"17:00\"",
		"    durationInMinutes: 60",
		"    timeZone: Europe/Dublin",
		"    utcOffset: \"+00:00\"",
		"    endUTCOffset: \"+00:00\"",
		"    weekdays:",
		"      - we",
		"    weeks:",
		"      - 1",
		"      - 3",
		"    locations:",
		"      - type: physical",
		"        title: Music Room",
		"      - type: online",
		"        title: Zoom",
		"    pricing:",
		"      perAsset:",
		"        currency: EUR",
		"        value: 3000",
		"      perPerson:",
		"        currency: EUR",
		"        value: 1500",
		"      prepay: optional",
		"      deadline: \"2026-12-29T18:00:00Z\"",
		"dates:",
		"  - \"2026-12-30\"",
		"dateMin: \"2026-12-30\"",
		"dateMax: \"2027-06-30\"",
		"prices:",
		"  - id: p1",
		"    term:",
		"      unit: hour",
		"      length: 1",
		"    amount:",
		"      currency: EUR",
		"      value: 3000",
		"    expenseQuantity: 1",
		"tags:",
		"  - music",
		"related:",
		"  contactus:",
		"    contacts:",
		"      c_teacher:",
		"        associated: true",
		"        rolesOfItem:",
		"          - teacher",
		"canceled:",
		"  at: \"2026-12-30T10:30:00Z\"",
		"  reason: Holiday",
		"adjustments:",
		"  slots:",
		"    weekly:",
		"      canceled:",
		"        at: \"2026-12-30T10:30:00Z\"",
		"        reason: Snow",
		"",
	}, "\n")
	if string(got.Content) != wantDefault {
		t.Fatalf("Default event Content:\n%s\nwant:\n%s", got.Content, wantDefault)
	}

	// Keep only verified contact IDs.
	filtered, err := KeepContactParticipants(got, map[string]bool{"c_ada": true, "c_bob": true})
	if err != nil {
		t.Fatalf("KeepContactParticipants: %v", err)
	}
	if len(filtered.ContactIDsToCheck) != 0 {
		t.Fatalf("ContactIDsToCheck after filter = %v, want empty", filtered.ContactIDsToCheck)
	}
	assertNoPrivate(t, filtered.Content, "u_secret_user")
	wantWithParticipants := strings.Replace(wantDefault,
		"tags:\n  - music\n",
		"tags:\n  - music\nparticipantIDs:\n  - c_ada\n  - c_bob\n",
		1,
	)
	if string(filtered.Content) != wantWithParticipants {
		t.Fatalf("Filtered event Content:\n%s\nwant:\n%s", filtered.Content, wantWithParticipants)
	}

	// Empty allowed set leaves participantIDs omitted.
	none, err := KeepContactParticipants(got, nil)
	if err != nil {
		t.Fatalf("KeepContactParticipants(nil): %v", err)
	}
	if string(none.Content) != wantDefault {
		t.Fatalf("Empty-set Content changed:\n%s", none.Content)
	}

	// Non-happening file passes through unchanged.
	plain := File{Path: "sneat/spaces/family1/space.yaml", Content: []byte("type: family\n")}
	same, err := KeepContactParticipants(plain, map[string]bool{"c_ada": true})
	if err != nil || string(same.Content) != string(plain.Content) {
		t.Fatalf("KeepContactParticipants(plain) = (%q, %v)", same.Content, err)
	}

	// In a personal Space, assetus links are kept in event, slot, and adjustment related maps.
	gotPersonalEv, ok, err := RecordFile("personal1", "personal", "ext/calendarius/happenings/h1", data)
	if err != nil || !ok {
		t.Fatalf("RecordFile(personal event) = (ok=%v, err=%v)", ok, err)
	}
	for _, wantAsset := range []string{"a_piano:", "a_event_asset:", "a_adj_asset:"} {
		if !strings.Contains(string(gotPersonalEv.Content), wantAsset) {
			t.Errorf("personal event missing %q:\n%s", wantAsset, gotPersonalEv.Content)
		}
	}
}

func TestRecordFile_ChangedDay(t *testing.T) {
	data := map[string]any{
		"happeningIDs": []any{"h1", "h2"},
		"movedHere": []any{
			map[string]any{
				"happeningID":  "h1",
				"slotID":       "weekly",
				"originalDate": "2026-12-29",
				"start":        map[string]any{"date": "2026-12-30", "time": "10:00"},
				"end":          map[string]any{"date": "2026-12-30", "time": "11:00"},
				"timeZone":     "Europe/Dublin",
				"canceled":     true,
				"requestID":    "PRIVATE_MOVED_REQ",
			},
		},
		"happeningAdjustments": map[string]any{
			"h1": map[string]any{
				"slots": map[string]any{
					"weekly": map[string]any{
						"adjustment": map[string]any{
							"repeats": "once",
							"start":   map[string]any{"date": "2026-12-30", "time": "14:00"},
							"end":     map[string]any{"date": "2026-12-30", "time": "15:00"},
							"related": map[string]any{
								"assetus": map[string]any{
									"assets": map[string]any{
										"a_day_asset": map[string]any{"associated": true},
									},
								},
							},
						},
						"canceled": map[string]any{
							"at":     "2026-12-30T09:00:00Z",
							"by":     map[string]any{"uid": "PRIVATE_DAY_UID"},
							"reason": "Rescheduled",
						},
						"requestIDs": []any{"PRIVATE_DAY_REQ"},
						"reservations": []any{
							map[string]any{"leaseID": "PRIVATE_DAY_LEASE", "requestID": "PRIVATE_RES_REQ"},
						},
					},
					"only_reservation": map[string]any{
						"requestIDs":   []any{"PRIVATE_ONLY_REQ"},
						"reservations": []any{map[string]any{"leaseID": "PRIVATE_ONLY_LEASE"}},
					},
				},
			},
			"h2": map[string]any{
				"slots": map[string]any{
					"s1": map[string]any{
						"reservations": []any{map[string]any{"leaseID": "PRIVATE_H2_LEASE"}},
					},
				},
			},
		},
	}

	got, ok, err := RecordFile("family1", "family", "ext/calendarius/days/2026-12-30", data)
	if err != nil {
		t.Fatalf("RecordFile(day): %v", err)
	}
	if !ok {
		t.Fatal("RecordFile(day) returned false")
	}
	if got.Path != "sneat/spaces/family1/calendarius/days/2026-12-30.yaml" {
		t.Fatalf("Path = %q", got.Path)
	}
	want := strings.Join([]string{
		"happeningIDs:",
		"  - h1",
		"  - h2",
		"movedHere:",
		"  - happeningID: h1",
		"    slotID: weekly",
		"    originalDate: \"2026-12-29\"",
		"    start:",
		"      date: \"2026-12-30\"",
		"      time: \"10:00\"",
		"    end:",
		"      date: \"2026-12-30\"",
		"      time: \"11:00\"",
		"    timeZone: Europe/Dublin",
		"    canceled: true",
		"happeningAdjustments:",
		"  h1:",
		"    slots:",
		"      weekly:",
		"        adjustment:",
		"          repeats: once",
		"          start:",
		"            date: \"2026-12-30\"",
		"            time: \"14:00\"",
		"          end:",
		"            date: \"2026-12-30\"",
		"            time: \"15:00\"",
		"        canceled:",
		"          at: \"2026-12-30T09:00:00Z\"",
		"          reason: Rescheduled",
		"",
	}, "\n")
	if string(got.Content) != want {
		t.Fatalf("Content:\n%s\nwant:\n%s", got.Content, want)
	}
	assertNoPrivate(t, got.Content,
		"PRIVATE_MOVED_REQ", "PRIVATE_DAY_UID", "PRIVATE_DAY_REQ",
		"PRIVATE_DAY_LEASE", "PRIVATE_RES_REQ", "PRIVATE_ONLY_REQ",
		"PRIVATE_ONLY_LEASE", "PRIVATE_H2_LEASE", "only_reservation",
		"a_day_asset", "assetus",
	)

	// In a personal Space, assetus links inside day adjustments are kept.
	gotPersonalDay, ok, err := RecordFile("personal1", "personal", "ext/calendarius/days/2026-12-30", data)
	if err != nil || !ok {
		t.Fatalf("RecordFile(personal day) = (ok=%v, err=%v)", ok, err)
	}
	if !strings.Contains(string(gotPersonalDay.Content), "a_day_asset:") {
		t.Fatalf("personal day missing assetus related link:\n%s", gotPersonalDay.Content)
	}
}

func TestRecordFile_AssetVehicleDocumentAndVisibility(t *testing.T) {
	acq := time.Date(2025, 5, 1, 10, 0, 0, 0, time.FixedZone("IST", 3600))

	// 1. Vehicle asset with every private field present.
	vehicle := map[string]any{
		"name":                "Family Car",
		"description":         "Blue estate",
		"category":            "vehicles",
		"type":                "car",
		"status":              "active",
		"condition":           "good",
		"visibility":          "family",
		"notes":               "Winter tyres in garage",
		"location":            "Driveway",
		"tags":                []any{"car", "family"},
		"acquisitionDate":     acq,
		"yearOfBuild":         2022,
		"dateOfBuild":         "2022-03-01",
		"dateOfPurchase":      "2025-05-01",
		"dateInsuredTill":     "2027-05-01",
		"dateCertifiedTill":   "2027-03-01",
		"purchasePrice":       map[string]any{"currency": "EUR", "value": 24500.5},
		"estimatedValue":      map[string]any{"currency": "EUR", "value": 21000.0},
		"groupID":             "grp_cars",
		"parentAssetID":       "a_garage",
		"sameAssetID":         "a_other",
		"relatedAs":           "primary",
		"subAssets":           []any{map[string]any{"id": "a_roofbox", "title": "Roof Box", "type": "other", "countryID": "IE", "subType": "rack", "expires": "2030-01-01"}},
		"memberIDs":           []any{"PRIVATE_MEMBER_1"},
		"membersInfo":         []any{map[string]any{"id": "PRIVATE_MEMBER_2", "title": "PRIVATE_MNAME"}},
		"geo":                 map[string]any{"lat": 53.3498, "lng": -6.2603},
		"fieldsStr":           map[string]any{"pin": "PRIVATE_FREEFORM"},
		"liabilities":         []any{map[string]any{"id": "PRIVATE_LIAB"}},
		"notUsedServiceTypes": []any{"PRIVATE_SVC"},
		"photos":              []any{"PRIVATE_PHOTO"},
		"imageMedia":          map[string]any{"main": map[string]any{"id": "PRIVATE_IMG"}},
		"spaceIDs":            []any{"PRIVATE_SPACE"},
		"createdBy":           "PRIVATE_CREATOR",
		"extraType":           "vehicle",
		"extra": map[string]any{
			"make":              "Toyota",
			"model":             "Corolla",
			"regNumber":         "221-D-12345",
			"vin":               "PRIVATE_VIN_123456",
			"hullOrTailNumber":  "PRIVATE_TAIL",
			"engineData":        map[string]any{"engineSerialNumber": "PRIVATE_ENGINE"},
			"nctExpires":        "2027-03-01",
			"taxExpires":        "2027-04-01",
			"nextServiceDue":    "2027-01-15",
			"warrantyExpiresOn": "2028-05-01",
		},
	}

	got, ok, err := RecordFile("family1", "family", "ext/assetus/assets/a_car", vehicle)
	if err != nil {
		t.Fatalf("RecordFile(vehicle): %v", err)
	}
	if !ok {
		t.Fatal("RecordFile(vehicle) returned false")
	}
	if got.Path != "sneat/spaces/family1/assetus/assets/a_car.yaml" {
		t.Fatalf("Path = %q", got.Path)
	}
	wantVehicle := strings.Join([]string{
		"name: Family Car",
		"description: Blue estate",
		"category: vehicles",
		"type: car",
		"status: active",
		"condition: good",
		"notes: Winter tyres in garage",
		"location: Driveway",
		"tags:",
		"  - car",
		"  - family",
		"acquisitionDate: \"2025-05-01T09:00:00Z\"",
		"yearOfBuild: 2022",
		"dateOfBuild: \"2022-03-01\"",
		"dateOfPurchase: \"2025-05-01\"",
		"dateInsuredTill: \"2027-05-01\"",
		"dateCertifiedTill: \"2027-03-01\"",
		"purchasePrice:",
		"  currency: EUR",
		"  value: 24500.5",
		"estimatedValue:",
		"  currency: EUR",
		"  value: 21000",
		"groupID: grp_cars",
		"extra:",
		"  make: Toyota",
		"  model: Corolla",
		"  regNumber: 221-D-12345",
		"  nctExpires: \"2027-03-01\"",
		"  taxExpires: \"2027-04-01\"",
		"  nextServiceDue: \"2027-01-15\"",
		"  warrantyExpiresOn: \"2028-05-01\"",
		"",
	}, "\n")
	if string(got.Content) != wantVehicle {
		t.Fatalf("Vehicle Content:\n%s\nwant:\n%s", got.Content, wantVehicle)
	}
	assertNoPrivate(t, got.Content,
		"PRIVATE_MEMBER_1", "PRIVATE_MEMBER_2", "PRIVATE_MNAME", "53.3498",
		"PRIVATE_FREEFORM", "PRIVATE_LIAB", "PRIVATE_SVC", "PRIVATE_PHOTO",
		"PRIVATE_IMG", "PRIVATE_SPACE", "PRIVATE_CREATOR", "PRIVATE_VIN_123456",
		"PRIVATE_TAIL", "PRIVATE_ENGINE", "subAssets", "a_roofbox", "Roof Box",
	)

	// subAssets must also be omitted in a personal Space.
	gotPersonalCar, ok, err := RecordFile("personal1", "personal", "ext/assetus/assets/a_car", vehicle)
	if err != nil || !ok {
		t.Fatalf("RecordFile(personal vehicle) = (ok=%v, err=%v)", ok, err)
	}
	assertNoPrivate(t, gotPersonalCar.Content, "subAssets", "a_roofbox", "Roof Box")
	// IDs of other assets are saved only here: in a shared Space they could point to a private asset.
	assertNoPrivate(t, got.Content, "a_garage", "a_other", "relatedAs")
	for _, want := range []string{"parentAssetID: a_garage\n", "sameAssetID: a_other\n", "relatedAs: primary\n"} {
		if !strings.Contains(string(gotPersonalCar.Content), want) {
			t.Fatalf("personal vehicle misses %q:\n%s", want, gotPersonalCar.Content)
		}
	}

	// 2. Passport document asset: never saves number, regNumber, batchNumber, or issuedBy.
	passport := map[string]any{
		"name":       "Passport",
		"category":   "document",
		"type":       "passport",
		"status":     "active",
		"visibility": "family",
		"extraType":  "document",
		"extra": map[string]any{
			"number":         "PRIVATE_PASSPORT_NO",
			"regNumber":      "PRIVATE_DOC_REG_NO",
			"batchNumber":    "PRIVATE_BATCH_NO",
			"issuedBy":       "PRIVATE_ISSUER",
			"issuedOn":       "2020-01-10",
			"effectiveFrom":  "2020-01-10",
			"expiresOn":      "2030-01-10",
			"coversAssetID":  "a_car",
			"insuredAssetID": "a_home",
		},
	}
	gotDoc, ok, err := RecordFile("family1", "family", "ext/assetus/assets/a_pass", passport)
	if err != nil || !ok {
		t.Fatalf("RecordFile(passport) = (%v, %v, %v)", gotDoc, ok, err)
	}
	wantDoc := strings.Join([]string{
		"name: Passport",
		"category: document",
		"type: passport",
		"status: active",
		"extra:",
		"  issuedOn: \"2020-01-10\"",
		"  effectiveFrom: \"2020-01-10\"",
		"  expiresOn: \"2030-01-10\"",
		"",
	}, "\n")
	if string(gotDoc.Content) != wantDoc {
		t.Fatalf("Passport Content:\n%s\nwant:\n%s", gotDoc.Content, wantDoc)
	}
	assertNoPrivate(t, gotDoc.Content, "PRIVATE_PASSPORT_NO", "PRIVATE_DOC_REG_NO", "PRIVATE_BATCH_NO", "PRIVATE_ISSUER", "a_car", "a_home")
	gotPersonalDoc, ok, err := RecordFile("personal1", "personal", "ext/assetus/assets/a_pass", passport)
	if err != nil || !ok || !strings.Contains(string(gotPersonalDoc.Content), "  coversAssetID: a_car\n  insuredAssetID: a_home\n") {
		t.Fatalf("RecordFile(personal passport) = (%s, %v, %v)", gotPersonalDoc.Content, ok, err)
	}

	// 3. Other extras (dwelling, utility, digital_asset, valuable, appliance, electronics):
	// allowed dates/prices/make/model kept; serial/account/identifier/certificate stripped.
	otherExtra := map[string]any{
		"name":       "Broadband & Safe",
		"category":   "utility",
		"status":     "active",
		"visibility": "family",
		"extraType":  "utility",
		"extra": map[string]any{
			"make":              "Acme",
			"model":             "RouterX",
			"regNumber":         "PRIVATE_NON_VEHICLE_REG",
			"serialNumber":      "PRIVATE_SERIAL",
			"imei":              "PRIVATE_IMEI",
			"accountNumber":     "PRIVATE_ACCOUNT",
			"identifier":        "PRIVATE_LICENCE",
			"certificateNumber": "PRIVATE_CERT",
			"frameNumber":       "PRIVATE_FRAME",
			"installedOn":       "2024-01-01",
			"renewalDate":       "2027-01-01",
			"contractEndsOn":    "2027-06-01",
			"appraisalDate":     "2026-01-01",
			"rent_price":        map[string]any{"currency": "EUR", "value": 1500.0},
			"monthlyCost":       map[string]any{"currency": "EUR", "value": int64(4500)},
			"renewalCost":       map[string]any{"currency": "EUR", "value": int64(1200)},
			"appraisedValue":    map[string]any{"currency": "EUR", "value": int64(90000)},
			"insuredValue":      map[string]any{"currency": "EUR", "value": int64(80000)},
		},
	}
	gotOther, ok, err := RecordFile("family1", "family", "ext/assetus/assets/a_util", otherExtra)
	if err != nil || !ok {
		t.Fatalf("RecordFile(utility) = (%v, %v, %v)", gotOther, ok, err)
	}
	assertNoPrivate(t, gotOther.Content,
		"PRIVATE_NON_VEHICLE_REG", "PRIVATE_SERIAL", "PRIVATE_IMEI",
		"PRIVATE_ACCOUNT", "PRIVATE_LICENCE", "PRIVATE_CERT", "PRIVATE_FRAME",
	)
	if !strings.Contains(string(gotOther.Content), "renewalDate: \"2027-01-01\"") ||
		!strings.Contains(string(gotOther.Content), "monthlyCost:") {
		t.Fatalf("utility Content missing allowed fields:\n%s", gotOther.Content)
	}

	// 4. Visibility private: skipped in shared spaces, saved in personal space.
	privAsset := map[string]any{
		"name":       "Personal Diary",
		"category":   "books",
		"status":     "active",
		"visibility": "private",
	}
	if _, ok, err := RecordFile("family1", "family", "ext/assetus/assets/a_priv", privAsset); err != nil || ok {
		t.Fatalf("private asset in family space = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	gotPersonal, ok, err := RecordFile("personal1", "personal", "ext/assetus/assets/a_priv", privAsset)
	if err != nil || !ok {
		t.Fatalf("private asset in personal space = (ok=%v, err=%v), want (true, nil)", ok, err)
	}
	// Older Personal Spaces are stored with the type "private".
	if gotOld, ok, err := RecordFile("personal1", "private", "ext/assetus/assets/a_priv", privAsset); err != nil || !ok || string(gotOld.Content) != string(gotPersonal.Content) {
		t.Fatalf("private asset in an older personal space = (%s, %v, %v)", gotOld.Content, ok, err)
	}
	for _, spaceType := range []string{"family", "personal"} {
		if _, ok, err := RecordFile("s1", spaceType, "ext/assetus/assets/a_debt", map[string]any{"name": "Loan", "category": "debt"}); err != nil || ok {
			t.Fatalf("debt in a %s space = (ok=%v, err=%v), want (false, nil)", spaceType, ok, err)
		}
	}
	if gotPersonal.Path != "sneat/spaces/personal1/assetus/assets/a_priv.yaml" {
		t.Fatalf("Path = %q", gotPersonal.Path)
	}
}

func TestRecordFile_List(t *testing.T) {
	zero := int64(0)
	data := map[string]any{
		"type":      "buy",
		"title":     "Groceries",
		"emoji":     "🛒",
		"count":     3,
		"userIDs":   []any{"PRIVATE_UID"},
		"spaceIDs":  []any{"PRIVATE_SPACE"},
		"createdBy": "PRIVATE_CREATOR",
		"recentItems": []any{
			map[string]any{"title": "PRIVATE_RECENT"},
		},
		"items": []any{
			map[string]any{
				"id":                    "PRIVATE_ITEM_ID_1",
				"title":                 "Milk",
				"status":                "active",
				"quantity":              2.0,
				"unit":                  "L",
				"currency":              "EUR",
				"regularUnitPriceMinor": int64(149),
				"photo":                 map[string]any{"id": "PRIVATE_PHOTO"},
				"linkage":               map[string]any{"relatedIDs": []any{"PRIVATE_LINK"}},
				"sourceManagement":      map[string]any{"source": "PRIVATE_SOURCE"},
				"dateTask":              map[string]any{"happeningID": "PRIVATE_TASK"},
				"createdBy":             "PRIVATE_ITEM_CREATOR",
			},
			map[string]any{
				"id":                    "PRIVATE_ITEM_ID_2",
				"title":                 "Free sample",
				"status":                "done",
				"currency":              "EUR",
				"regularUnitPriceMinor": &zero,
			},
			map[string]any{
				"id":                "PRIVATE_ITEM_ID_3",
				"title":             "Arrival",
				"status":            "active",
				"tmdbID":            json.Number("329865"),
				"year":              2016,
				"posterURL":         "PRIVATE_POSTER",
				"overview":          "PRIVATE_OVERVIEW",
				"trailerYouTubeKey": "PRIVATE_TRAILER",
				"cast":              []any{"PRIVATE_CAST"},
				"watchWith":         map[string]any{"mode": "contact", "ref": "PRIVATE_WATCH_REF"},
			},
		},
	}

	got, ok, err := RecordFile("family1", "family", "listus/lists/buy!groceries", data)
	if err != nil || !ok {
		t.Fatalf("RecordFile(list) = (ok=%v, err=%v)", ok, err)
	}
	if got.Path != "sneat/spaces/family1/listus/lists/buy!groceries.yaml" {
		t.Fatalf("Path = %q", got.Path)
	}
	want := strings.Join([]string{
		"type: buy",
		"title: Groceries",
		`emoji: "\U0001F6D2"`,
		"items:",
		"  - title: Milk",
		"    status: active",
		"    quantity: 2",
		"    unit: L",
		"    currency: EUR",
		"    regularUnitPriceMinor: 149",
		"  - title: Free sample",
		"    status: done",
		"    currency: EUR",
		"    regularUnitPriceMinor: 0",
		"  - title: Arrival",
		"    status: active",
		"    tmdbID: 329865",
		"    year: 2016",
		"",
	}, "\n")
	if string(got.Content) != want {
		t.Fatalf("List Content:\n%s\nwant:\n%s", got.Content, want)
	}
	assertNoPrivate(t, got.Content,
		"PRIVATE_UID", "PRIVATE_SPACE", "PRIVATE_CREATOR", "PRIVATE_RECENT",
		"PRIVATE_ITEM_ID_1", "PRIVATE_ITEM_ID_2", "PRIVATE_ITEM_ID_3",
		"PRIVATE_PHOTO", "PRIVATE_LINK", "PRIVATE_SOURCE", "PRIVATE_TASK",
		"PRIVATE_ITEM_CREATOR", "PRIVATE_POSTER", "PRIVATE_OVERVIEW",
		"PRIVATE_TRAILER", "PRIVATE_CAST", "PRIVATE_WATCH_REF",
	)
}

func TestRecordFile_UnsupportedAndDeterministic(t *testing.T) {
	if _, ok, err := RecordFile("family1", "family", "ext/ovdb/grants/github", map[string]any{"autoSave": true}); err != nil || ok {
		t.Fatalf("unsupported kind = (ok=%v, err=%v), want (false, nil)", ok, err)
	}

	// Deterministic bytes across repeated runs with map keys and typed slices.
	a := map[string]any{
		"type":   "person",
		"status": "active",
		"title":  "Test",
		"phones": map[string]any{
			"+2": map[string]any{"type": "work"},
			"+1": map[string]any{"type": "home"},
		},
		"roles": []string{"b", "a"},
		"tags":  []string{"t1"},
	}
	first, ok, err := RecordFile("family1", "family", "ext/contactus/contacts/c1", a)
	if err != nil || !ok {
		t.Fatalf("RecordFile: ok=%v err=%v", ok, err)
	}
	for range 20 {
		next, ok, err := RecordFile("family1", "family", "ext/contactus/contacts/c1", a)
		if err != nil || !ok {
			t.Fatalf("RecordFile repeat: ok=%v err=%v", ok, err)
		}
		if string(next.Content) != string(first.Content) {
			t.Fatalf("non-deterministic YAML:\n%s\nvs\n%s", next.Content, first.Content)
		}
	}
}

func TestREADME(t *testing.T) {
	if READMEPath != "sneat/README.md" {
		t.Fatalf("READMEPath = %q", READMEPath)
	}
	text := README()
	for _, want := range []string{
		"Sneat Cloud",
		"main copy",
		"replaced",
		"space.yaml",
		"contactus/contacts/",
		"calendarius/happenings/",
		"calendarius/days/",
		"assetus/assets/",
		"listus/lists/",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("README() missing %q:\n%s", want, text)
		}
	}
}

func TestRecordFile_EmptyAndTypedValueEdgeCases(t *testing.T) {
	// Nested maps containing only stripped/empty fields must be omitted cleanly.
	contactEmptyNested := map[string]any{
		"type":     "person",
		"names":    map[string]any{"userName": "PRIVATE_ONLY"},
		"address":  map[string]any{"secret": "PRIVATE_ONLY"},
		"phones":   map[string]any{"": map[string]any{"type": "mobile"}},
		"timezone": map[string]any{"secret": "PRIVATE_ONLY"},
		"related": map[string]any{
			"contactus": map[string]any{
				"contacts": map[string]any{
					"c_empty": map[string]any{
						"rolesOfItem": map[string]any{"": map[string]any{}},
					},
					"c_nil": nil,
				},
			},
		},
	}
	got, ok, err := RecordFile("family1", "family", "ext/contactus/contacts/c_min", contactEmptyNested)
	if err != nil || !ok || string(got.Content) != "type: person\n" {
		t.Fatalf("empty nested contact = (%q, %v, %v)", got.Content, ok, err)
	}

	// Event with empty/private-only slots, prices, dates, adjustments, and typed slices.
	zeroTime := time.Time{}
	nonZeroPtr := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	var nilTimePtr *time.Time
	eventEdge := map[string]any{
		"type":   "single",
		"status": "active",
		"title":  "Edge",
		"slots": map[string]any{
			"empty_slot": map[string]any{
				"start":     map[string]any{"unknown": "x"},
				"locations": []map[string]any{{"secret": "x"}},
				"pricing":   map[string]any{"perAsset": map[string]any{"value": math.NaN()}, "deadline": zeroTime},
			},
		},
		"prices": []map[string]any{
			{"unknown": "x"},
		},
		"canceled":    map[string]any{"by": map[string]any{"uid": "PRIVATE"}},
		"adjustments": map[string]any{"slots": map[string]any{}},
	}
	gotEv, ok, err := RecordFile("family1", "family", "ext/calendarius/happenings/h_edge", eventEdge)
	if err != nil || !ok {
		t.Fatalf("eventEdge = (%v, %v)", ok, err)
	}
	wantEv := "type: single\nstatus: active\ntitle: Edge\n"
	if string(gotEv.Content) != wantEv {
		t.Fatalf("eventEdge Content:\n%s\nwant:\n%s", gotEv.Content, wantEv)
	}

	// Event with no slots, no prices, typed []int weeks, *time.Time and non-RFC3339 string times.
	eventTyped := map[string]any{
		"type":  "recurring",
		"title": "Typed",
		"slots": map[string]any{
			"s1": map[string]any{
				"weeks": []int{2},
				"pricing": map[string]any{
					"perAsset":  map[string]any{"currency": "EUR", "value": int(10)},
					"perPerson": map[string]any{"currency": "EUR", "value": json.Number("5.5")},
					"deadline":  &nonZeroPtr,
				},
			},
		},
		"canceled": map[string]any{"at": "2026-12-30"},
	}
	gotEvTyped, ok, err := RecordFile("family1", "family", "ext/calendarius/happenings/h_typed", eventTyped)
	if err != nil || !ok {
		t.Fatalf("eventTyped = (%v, %v)", ok, err)
	}
	if !strings.Contains(string(gotEvTyped.Content), "deadline: \"2026-12-30T08:00:00Z\"") ||
		!strings.Contains(string(gotEvTyped.Content), "at: \"2026-12-30\"") {
		t.Fatalf("eventTyped missing expected time values:\n%s", gotEvTyped.Content)
	}

	// CalendarDay with only empty movedHere and only reservation adjustments.
	dayEmpty := map[string]any{
		"happeningIDs": []any{"h1"},
		"movedHere":    []any{map[string]any{"requestID": "PRIVATE"}},
		"happeningAdjustments": map[string]any{
			"h1": map[string]any{"slots": map[string]any{"s1": map[string]any{"requestIDs": []any{"r1"}}}},
		},
	}
	gotDay, ok, err := RecordFile("family1", "family", "ext/calendarius/days/2026-12-31", dayEmpty)
	if err != nil || !ok || string(gotDay.Content) != "happeningIDs:\n  - h1\n" {
		t.Fatalf("dayEmpty = (%q, %v, %v)", gotDay.Content, ok, err)
	}

	// Asset with empty subAssets, private-only extra, float/NaN yearOfBuild, nil *time.Time, empty string time.
	assetEmpty := map[string]any{
		"name":            "Plain",
		"category":        "other",
		"status":          "active",
		"visibility":      "family",
		"acquisitionDate": nilTimePtr,
		"yearOfBuild":     float64(2020),
		"subAssets":       []any{map[string]any{"unknown": "x"}},
		"extraType":       "document",
		"extra":           map[string]any{"number": "PRIVATE_DOC_NO"},
	}
	gotAsset, ok, err := RecordFile("family1", "family", "ext/assetus/assets/a_plain", assetEmpty)
	if err != nil || !ok {
		t.Fatalf("assetEmpty = (%v, %v)", ok, err)
	}
	if strings.Contains(string(gotAsset.Content), "PRIVATE_DOC_NO") ||
		!strings.Contains(string(gotAsset.Content), "yearOfBuild: 2020") {
		t.Fatalf("assetEmpty Content:\n%s", gotAsset.Content)
	}

	// Numeric and time edge cases directly.
	if _, ok := toInt64(math.NaN()); ok {
		t.Fatal("toInt64(NaN) should be false")
	}
	if readTimeRFC3339("") != "" {
		t.Fatal("readTimeRFC3339 empty string should be empty")
	}

	// Minimal event with no slots and minimal day with no movedHere.
	if gotMinEv, ok, err := RecordFile("family1", "family", "ext/calendarius/happenings/h_min", map[string]any{"title": "Min"}); err != nil || !ok || string(gotMinEv.Content) != "title: Min\n" {
		t.Fatalf("min event = (%q, %v, %v)", gotMinEv.Content, ok, err)
	}
	if gotMinDay, ok, err := RecordFile("family1", "family", "ext/calendarius/days/2026-12-31", map[string]any{"happeningIDs": []any{"h1"}}); err != nil || !ok || string(gotMinDay.Content) != "happeningIDs:\n  - h1\n" {
		t.Fatalf("min day = (%q, %v, %v)", gotMinDay.Content, ok, err)
	}

	// List with empty items and no items.
	listEmptyItems := map[string]any{
		"type":  "buy",
		"title": "Empty",
		"items": []any{map[string]any{"photo": map[string]any{"id": "PRIVATE"}}},
	}
	gotList, ok, err := RecordFile("family1", "family", "ext/listus/lists/buy!empty", listEmptyItems)
	if err != nil || !ok || string(gotList.Content) != "type: buy\ntitle: Empty\n" {
		t.Fatalf("listEmptyItems = (%q, %v, %v)", gotList.Content, ok, err)
	}
	listNoItems := map[string]any{"type": "buy", "title": "None"}
	gotListNone, ok, err := RecordFile("family1", "family", "ext/listus/lists/buy!none", listNoItems)
	if err != nil || !ok || string(gotListNone.Content) != "type: buy\ntitle: None\n" {
		t.Fatalf("listNoItems = (%q, %v, %v)", gotListNone.Content, ok, err)
	}
}

func assertNoPrivate(t *testing.T, content []byte, secrets ...string) {
	t.Helper()
	s := string(content)
	for _, secret := range secrets {
		if strings.Contains(s, secret) {
			t.Errorf("private value %q leaked into YAML:\n%s", secret, s)
		}
	}
}
