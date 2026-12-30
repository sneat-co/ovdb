// Package save4ovdb converts allowlisted Sneat Space Firestore records into
// deterministic YAML files and commits them onto an exact GitHub branch head.
//
// Allowlisted record kinds and Firestore fields (everything else is omitted):
//
//	Kind        | Firestore path (under spaces/{spaceID})  | Repository path (under sneat/spaces/{spaceID}) | Included Firestore fields
//	------------|------------------------------------------|------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------
//	Space       | ""                                       | space.yaml                                     | type, title
//	Contact     | ext/contactus/contacts/{id}              | contactus/contacts/{id}.yaml                   | type, status, title, names.{firstName,middleName,lastName,fullName,nickName}, gender, ageGroup, species, dob, address.{countryID,zipCode,state,city,lines}, phones.*.{type,title,original,isPrimary,note,tags}, emails.*.{type,title,original,isPrimary,note,tags}, countryID, timezone.{iana,offsetMinutes}, roles, tags, parentID, relatedAs, related.*.*.*.{associated,note,rolesOfItem,rolesToItem,subPaths}
//	Event       | ext/calendarius/happenings/{id}          | calendarius/happenings/{id}.yaml               | type, kind, status, title, summary, description, slots.*.{repeats,start.{date,time},end.{date,time},durationInMinutes,timeZone,utcOffset,endUTCOffset,weekdays,weeks,locations[].{type/Type,title/Title},pricing.{perAsset.{currency,value},perPerson.{currency,value},prepay,deadline},related}, dates, dateMin, dateMax, prices[].{id,term.{unit,length},amount.{currency,value},expenseQuantity}, tags, participantIDs (only verified contact IDs via KeepContactParticipants), related, canceled.{at,reason}, adjustments.slots.*.{adjustment,canceled.{at,reason}}
//	Changed day | ext/calendarius/days/{date}              | calendarius/days/{date}.yaml                   | happeningIDs, movedHere[].{happeningID,slotID,originalDate,start.{date,time},end.{date,time},timeZone,canceled}, happeningAdjustments.*.slots.*.{adjustment,canceled.{at,reason}}
//	Asset       | ext/assetus/assets/{id}                  | assetus/assets/{id}.yaml                       | name, description, category, type, status, condition, notes, location, tags, acquisitionDate, yearOfBuild, dateOfBuild, dateOfPurchase, dateInsuredTill, dateCertifiedTill, purchasePrice.{currency,value}, estimatedValue.{currency,value}, groupID, parentAssetID, sameAssetID, relatedAs, extra.{make,model,regNumber (vehicles only),nctExpires,taxExpires,nextServiceDue,warrantyExpiresOn,installedOn,issuedOn,effectiveFrom,expiresOn,renewalDate,contractEndsOn,appraisalDate,coversAssetID,insuredAssetID,rent_price.{currency,value},monthlyCost.{currency,value},renewalCost.{currency,value},appraisedValue.{currency,value},insuredValue.{currency,value}}
//	List        | ext/listus/lists/{id}                    | listus/lists/{id}.yaml                         | type, title, emoji, items[].{title,status,quantity,unit,currency,regularUnitPriceMinor,tmdbID,year}
//
// Asset records with visibility == "private" are omitted unless spaceType == "personal"
// (or its older name "private"), and those with category == "debt" always.
// Related links to "assetus" are omitted unless spaceType == "personal".
// Extension record paths are accepted both with and without the "ext/" prefix.
package save4ovdb

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sneat-co/sneat-go-core/coretypes"
	"gopkg.in/yaml.v3"
)

// READMEPath is the repository path for the top-level Sneat folder notice.
const READMEPath = "sneat/README.md"

// File is one repository file produced from a Space record.
type File struct {
	Path    string
	Content []byte
	// ContactIDsToCheck lists candidate participant IDs from a Happening record
	// that may be either contact IDs or user IDs. None are written to Content
	// until the caller resolves contacts and calls KeepContactParticipants.
	ContactIDsToCheck []string

	happening *happeningDoc
}

type recordKind int

const (
	kindNone recordKind = iota
	kindSpace
	kindContact
	kindEvent
	kindDay
	kindAsset
	kindList
)

// SpaceFolder returns the repository folder for spaceID ("sneat/spaces/<id>")
// with no trailing slash, or an error if spaceID is unsafe as a path segment.
func SpaceFolder(spaceID string) (string, error) {
	encoded, err := encodeSegment(spaceID)
	if err != nil {
		return "", fmt.Errorf("invalid space ID: %w", err)
	}
	return "sneat/spaces/" + encoded, nil
}

// FilePath maps a spaceID and a Firestore path relative to spaces/{spaceID} to
// its repository path. It returns ("", false) for unsupported record kinds or
// invalid IDs.
func FilePath(spaceID, recordPath string) (string, bool) {
	_, path, ok, err := resolvePath(spaceID, recordPath)
	if err != nil || !ok {
		return "", false
	}
	return path, true
}

// RecordFile projects one Firestore document into a deterministic YAML file
// containing only allowlisted fields. A false result with nil error means the
// kind or record is not saved, so callers should delete any existing file at
// its repository path.
func RecordFile(spaceID, spaceType, recordPath string, data map[string]any) (File, bool, error) {
	kind, path, ok, err := resolvePath(spaceID, recordPath)
	if err != nil || !ok {
		return File{}, false, err
	}
	// Older Personal Spaces are stored with the type "private".
	includeAssetLinks := coretypes.CanonicalSpaceType(coretypes.SpaceType(spaceType)) == coretypes.SpaceTypePersonal
	switch kind {
	case kindSpace:
		doc := buildSpaceDoc(data)
		content, err := encodeYAML(doc)
		return File{Path: path, Content: content}, true, err

	case kindContact:
		doc := buildContactDoc(data, includeAssetLinks)
		content, err := encodeYAML(doc)
		return File{Path: path, Content: content}, true, err

	case kindEvent:
		doc, candidates := buildHappeningDoc(data, includeAssetLinks)
		content, err := encodeYAML(doc)
		f := File{Path: path, Content: content, ContactIDsToCheck: candidates}
		if len(candidates) > 0 {
			f.happening = &doc
		}
		return f, true, err

	case kindDay:
		doc := buildCalendarDayDoc(data, includeAssetLinks)
		content, err := encodeYAML(doc)
		return File{Path: path, Content: content}, true, err

	case kindAsset:
		if readString(data, "category") == "debt" {
			return File{}, false, nil // debts are not saved, in whatever record they are kept
		}
		if readString(data, "visibility") == "private" && !includeAssetLinks {
			return File{}, false, nil
		}
		doc := buildAssetDoc(data, includeAssetLinks)
		content, err := encodeYAML(doc)
		return File{Path: path, Content: content}, true, err

	default: // kindList
		doc := buildListDoc(data)
		content, err := encodeYAML(doc)
		return File{Path: path, Content: content}, true, err
	}
}

// KeepContactParticipants returns a copy of file with participantIDs written
// containing only the candidates present in contactIDs (sorted). Candidates not
// in contactIDs (such as user IDs) are dropped and ContactIDsToCheck is cleared.
func KeepContactParticipants(file File, contactIDs map[string]bool) (File, error) {
	out := File{Path: file.Path, Content: file.Content}
	if file.happening == nil {
		return out, nil
	}
	var kept []string
	for _, id := range file.ContactIDsToCheck {
		if contactIDs[id] {
			kept = append(kept, id)
		}
	}
	doc := *file.happening
	doc.ParticipantIDs = kept
	content, err := encodeYAML(doc)
	out.Content = content
	return out, err
}

// README returns the plain-English text of sneat/README.md.
func README() string {
	return `# Sneat Space Backup

Sneat Cloud is the main copy of your Space data.

This folder is updated automatically whenever records change in Sneat App,
assistant tools, or CLI. Any edits made directly in this repository are not
read back by Sneat and will be replaced the next time that record changes in
Sneat Cloud.

Deleted records are removed from the current files here, while older versions
stay in your Git commit history.

## Folders

Each connected Space has its own folder under ` + "`sneat/spaces/{spaceID}/`" + `:

- ` + "`space.yaml`" + ` — Space type and title
- ` + "`contactus/contacts/`" + ` — Contacts
- ` + "`calendarius/happenings/`" + ` — Calendar events and recurring schedules
- ` + "`calendarius/days/`" + ` — Changed or cancelled calendar days
- ` + "`assetus/assets/`" + ` — Assets (private assets in shared Spaces, document numbers, and issuers are never saved)
- ` + "`listus/lists/`" + ` — Lists and list items
`
}

func resolvePath(spaceID, recordPath string) (recordKind, string, bool, error) {
	folder, err := SpaceFolder(spaceID)
	if err != nil {
		return kindNone, "", false, err
	}
	if recordPath == "" {
		return kindSpace, folder + "/space.yaml", true, nil
	}
	rel := strings.TrimPrefix(recordPath, "ext/")
	parts := strings.Split(rel, "/")
	if len(parts) != 3 {
		return kindNone, "", false, nil
	}
	ext, coll, id := parts[0], parts[1], parts[2]
	var kind recordKind
	switch ext + "/" + coll {
	case "contactus/contacts":
		kind = kindContact
	case "calendarius/happenings":
		kind = kindEvent
	case "calendarius/days":
		kind = kindDay
	case "assetus/assets":
		kind = kindAsset
	case "listus/lists":
		kind = kindList
	default:
		return kindNone, "", false, nil
	}
	encodedID, err := encodeSegment(id)
	if err != nil {
		return kindNone, "", false, fmt.Errorf("invalid record ID: %w", err)
	}
	return kind, folder + "/" + ext + "/" + coll + "/" + encodedID + ".yaml", true, nil
}

// encodeSegment validates an ID and encodes it into a reversible, lowercase-only
// filename segment so distinct IDs never collide on case-insensitive filesystems.
func encodeSegment(id string) (string, error) {
	if id == "" {
		return "", errors.New("id is empty")
	}
	if !utf8.ValidString(id) {
		return "", errors.New("id is not valid UTF-8")
	}
	if strings.HasPrefix(id, ".") || strings.Contains(id, "..") || strings.ContainsAny(id, `/\`) {
		return "", errors.New("id contains forbidden path characters")
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return "", errors.New("id contains control characters")
		}
	}
	reserved := isWindowsReserved(id)
	var b strings.Builder
	b.Grow(len(id))
	for i := 0; i < len(id); i++ {
		c := id[i]
		safe := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '!' || c == '~' ||
			(c == '.' && i < len(id)-1)
		if safe && (i != 0 || !reserved) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02x", c)
		}
	}
	return b.String(), nil
}

func isWindowsReserved(id string) bool {
	base, _, _ := strings.Cut(id, ".")
	switch strings.ToLower(base) {
	case "con", "prn", "aux", "nul",
		"com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9",
		"lpt1", "lpt2", "lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9":
		return true
	default:
		return false
	}
}

func encodeYAML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	err := enc.Encode(v)
	_ = enc.Close()
	return buf.Bytes(), err
}

// --- Space ---

type spaceDoc struct {
	Type  string `yaml:"type,omitempty"`
	Title string `yaml:"title,omitempty"`
}

func buildSpaceDoc(data map[string]any) spaceDoc {
	return spaceDoc{
		Type:  readString(data, "type"),
		Title: readString(data, "title"),
	}
}

// --- Contact ---

type contactDoc struct {
	Type      string                                           `yaml:"type,omitempty"`
	Status    string                                           `yaml:"status,omitempty"`
	Title     string                                           `yaml:"title,omitempty"`
	Names     *contactNamesDoc                                 `yaml:"names,omitempty"`
	Gender    string                                           `yaml:"gender,omitempty"`
	AgeGroup  string                                           `yaml:"ageGroup,omitempty"`
	Species   string                                           `yaml:"species,omitempty"`
	DoB       string                                           `yaml:"dob,omitempty"`
	Address   *addressDoc                                      `yaml:"address,omitempty"`
	Phones    map[string]*commChannelDoc                       `yaml:"phones,omitempty"`
	Emails    map[string]*commChannelDoc                       `yaml:"emails,omitempty"`
	CountryID string                                           `yaml:"countryID,omitempty"`
	Timezone  *timezoneDoc                                     `yaml:"timezone,omitempty"`
	Roles     []string                                         `yaml:"roles,omitempty"`
	Tags      []string                                         `yaml:"tags,omitempty"`
	ParentID  string                                           `yaml:"parentID,omitempty"`
	RelatedAs string                                           `yaml:"relatedAs,omitempty"`
	Related   map[string]map[string]map[string]*relatedItemDoc `yaml:"related,omitempty"`
}

type contactNamesDoc struct {
	FirstName  string `yaml:"firstName,omitempty"`
	MiddleName string `yaml:"middleName,omitempty"`
	LastName   string `yaml:"lastName,omitempty"`
	FullName   string `yaml:"fullName,omitempty"`
	NickName   string `yaml:"nickName,omitempty"`
}

type addressDoc struct {
	CountryID string `yaml:"countryID,omitempty"`
	ZipCode   string `yaml:"zipCode,omitempty"`
	State     string `yaml:"state,omitempty"`
	City      string `yaml:"city,omitempty"`
	Lines     string `yaml:"lines,omitempty"`
}

type commChannelDoc struct {
	Type      string   `yaml:"type,omitempty"`
	Title     string   `yaml:"title,omitempty"`
	Original  string   `yaml:"original,omitempty"`
	IsPrimary bool     `yaml:"isPrimary,omitempty"`
	Note      string   `yaml:"note,omitempty"`
	Tags      []string `yaml:"tags,omitempty"`
}

type timezoneDoc struct {
	Iana          string `yaml:"iana,omitempty"`
	OffsetMinutes int    `yaml:"offsetMinutes,omitempty"`
}

type relatedItemDoc struct {
	Associated  bool                       `yaml:"associated,omitempty"`
	Note        string                     `yaml:"note,omitempty"`
	RolesOfItem []string                   `yaml:"rolesOfItem,omitempty"`
	RolesToItem []string                   `yaml:"rolesToItem,omitempty"`
	SubPaths    map[string]*relatedItemDoc `yaml:"subPaths,omitempty"`
}

func buildContactDoc(data map[string]any, includeAssetLinks bool) contactDoc {
	return contactDoc{
		Type:      readString(data, "type"),
		Status:    readString(data, "status"),
		Title:     readString(data, "title"),
		Names:     extractContactNames(readMap(data, "names")),
		Gender:    readString(data, "gender"),
		AgeGroup:  readString(data, "ageGroup"),
		Species:   readString(data, "species"),
		DoB:       readString(data, "dob"),
		Address:   extractAddress(readMap(data, "address")),
		Phones:    extractCommChannels(readMap(data, "phones")),
		Emails:    extractCommChannels(readMap(data, "emails")),
		CountryID: readString(data, "countryID"),
		Timezone:  extractTimezone(readMap(data, "timezone")),
		Roles:     readStringSlice(data, "roles"),
		Tags:      readStringSlice(data, "tags"),
		ParentID:  readString(data, "parentID"),
		RelatedAs: readString(data, "relatedAs"),
		Related:   extractRelated(readMap(data, "related"), includeAssetLinks),
	}
}

func extractContactNames(m map[string]any) *contactNamesDoc {
	if len(m) == 0 {
		return nil
	}
	n := &contactNamesDoc{
		FirstName:  readString(m, "firstName"),
		MiddleName: readString(m, "middleName"),
		LastName:   readString(m, "lastName"),
		FullName:   readString(m, "fullName"),
		NickName:   readString(m, "nickName"),
	}
	if *n == (contactNamesDoc{}) {
		return nil
	}
	return n
}

func extractAddress(m map[string]any) *addressDoc {
	if len(m) == 0 {
		return nil
	}
	a := &addressDoc{
		CountryID: readString(m, "countryID"),
		ZipCode:   readString(m, "zipCode"),
		State:     readString(m, "state"),
		City:      readString(m, "city"),
		Lines:     readString(m, "lines"),
	}
	if *a == (addressDoc{}) {
		return nil
	}
	return a
}

func extractCommChannels(m map[string]any) map[string]*commChannelDoc {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]*commChannelDoc, len(m))
	for k, raw := range m {
		if k == "" {
			continue
		}
		cm := asMap(raw)
		c := &commChannelDoc{
			Type:      readString(cm, "type"),
			Title:     readString(cm, "title"),
			Original:  readString(cm, "original"),
			IsPrimary: readBool(cm, "isPrimary"),
			Note:      readString(cm, "note"),
			Tags:      readStringSlice(cm, "tags"),
		}
		out[k] = c
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractTimezone(m map[string]any) *timezoneDoc {
	if len(m) == 0 {
		return nil
	}
	tz := &timezoneDoc{
		Iana:          readString(m, "iana"),
		OffsetMinutes: readInt(m, "offsetMinutes"),
	}
	if *tz == (timezoneDoc{}) {
		return nil
	}
	return tz
}

func extractRelated(m map[string]any, includeAssetLinks bool) map[string]map[string]map[string]*relatedItemDoc {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]map[string]map[string]*relatedItemDoc)
	for extID, rawColls := range m {
		// In shared Spaces, links to assetus could expose private assets.
		if !includeAssetLinks && extID == "assetus" {
			continue
		}
		collsMap := asMap(rawColls)
		collsOut := make(map[string]map[string]*relatedItemDoc)
		for coll, rawItems := range collsMap {
			itemsMap := asMap(rawItems)
			itemsOut := make(map[string]*relatedItemDoc)
			for itemID, rawItem := range itemsMap {
				if item := extractRelatedItem(asMap(rawItem), true); item != nil {
					itemsOut[itemID] = item
				}
			}
			if len(itemsOut) > 0 {
				collsOut[coll] = itemsOut
			}
		}
		if len(collsOut) > 0 {
			out[extID] = collsOut
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractRelatedItem(m map[string]any, allowSubPaths bool) *relatedItemDoc {
	if len(m) == 0 {
		return nil
	}
	item := &relatedItemDoc{
		Associated:  readBool(m, "associated"),
		Note:        readString(m, "note"),
		RolesOfItem: sortedNonEmptyKeys(readMap(m, "rolesOfItem")),
		RolesToItem: sortedNonEmptyKeys(readMap(m, "rolesToItem")),
	}
	if allowSubPaths {
		if sp := readMap(m, "subPaths"); len(sp) > 0 {
			sub := make(map[string]*relatedItemDoc)
			for k, raw := range sp {
				if child := extractRelatedItem(asMap(raw), false); child != nil {
					sub[k] = child
				}
			}
			if len(sub) > 0 {
				item.SubPaths = sub
			}
		}
	}
	if !item.Associated && item.Note == "" && len(item.RolesOfItem) == 0 && len(item.RolesToItem) == 0 && len(item.SubPaths) == 0 {
		return nil
	}
	return item
}

// --- Event (Happening) and Changed Day ---

type happeningDoc struct {
	Type           string                                           `yaml:"type,omitempty"`
	Kind           string                                           `yaml:"kind,omitempty"`
	Status         string                                           `yaml:"status,omitempty"`
	Title          string                                           `yaml:"title,omitempty"`
	Summary        string                                           `yaml:"summary,omitempty"`
	Description    string                                           `yaml:"description,omitempty"`
	Slots          map[string]*happeningSlotDoc                     `yaml:"slots,omitempty"`
	Dates          []string                                         `yaml:"dates,omitempty"`
	DateMin        string                                           `yaml:"dateMin,omitempty"`
	DateMax        string                                           `yaml:"dateMax,omitempty"`
	Prices         []happeningPriceDoc                              `yaml:"prices,omitempty"`
	Tags           []string                                         `yaml:"tags,omitempty"`
	ParticipantIDs []string                                         `yaml:"participantIDs,omitempty"`
	Related        map[string]map[string]map[string]*relatedItemDoc `yaml:"related,omitempty"`
	Canceled       *cancellationDoc                                 `yaml:"canceled,omitempty"`
	Adjustments    *happeningAdjustmentDoc                          `yaml:"adjustments,omitempty"`
}

type dateTimeDoc struct {
	Date string `yaml:"date,omitempty"`
	Time string `yaml:"time,omitempty"`
}

type locationDoc struct {
	Type  string `yaml:"type,omitempty"`
	Title string `yaml:"title,omitempty"`
}

type moneyDoc struct {
	Currency string  `yaml:"currency,omitempty"`
	Value    float64 `yaml:"value,omitempty"`
}

type slotPaymentTermsDoc struct {
	PerAsset  *moneyDoc `yaml:"perAsset,omitempty"`
	PerPerson *moneyDoc `yaml:"perPerson,omitempty"`
	Prepay    string    `yaml:"prepay,omitempty"`
	Deadline  string    `yaml:"deadline,omitempty"`
}

type happeningSlotDoc struct {
	Repeats           string                                           `yaml:"repeats,omitempty"`
	Start             *dateTimeDoc                                     `yaml:"start,omitempty"`
	End               *dateTimeDoc                                     `yaml:"end,omitempty"`
	DurationInMinutes int                                              `yaml:"durationInMinutes,omitempty"`
	TimeZone          string                                           `yaml:"timeZone,omitempty"`
	UTCOffset         string                                           `yaml:"utcOffset,omitempty"`
	EndUTCOffset      string                                           `yaml:"endUTCOffset,omitempty"`
	Weekdays          []string                                         `yaml:"weekdays,omitempty"`
	Weeks             []int                                            `yaml:"weeks,omitempty"`
	Locations         []locationDoc                                    `yaml:"locations,omitempty"`
	Pricing           *slotPaymentTermsDoc                             `yaml:"pricing,omitempty"`
	Related           map[string]map[string]map[string]*relatedItemDoc `yaml:"related,omitempty"`
}

type priceTermDoc struct {
	Unit   string `yaml:"unit,omitempty"`
	Length int    `yaml:"length,omitempty"`
}

type happeningPriceDoc struct {
	ID              string        `yaml:"id,omitempty"`
	Term            *priceTermDoc `yaml:"term,omitempty"`
	Amount          *moneyDoc     `yaml:"amount,omitempty"`
	ExpenseQuantity int           `yaml:"expenseQuantity,omitempty"`
}

type cancellationDoc struct {
	At     string `yaml:"at,omitempty"`
	Reason string `yaml:"reason,omitempty"`
}

type slotAdjustmentDoc struct {
	Adjustment *happeningSlotDoc `yaml:"adjustment,omitempty"`
	Canceled   *cancellationDoc  `yaml:"canceled,omitempty"`
}

type happeningAdjustmentDoc struct {
	Slots map[string]*slotAdjustmentDoc `yaml:"slots,omitempty"`
}

type movedOccurrenceDoc struct {
	HappeningID  string       `yaml:"happeningID,omitempty"`
	SlotID       string       `yaml:"slotID,omitempty"`
	OriginalDate string       `yaml:"originalDate,omitempty"`
	Start        *dateTimeDoc `yaml:"start,omitempty"`
	End          *dateTimeDoc `yaml:"end,omitempty"`
	TimeZone     string       `yaml:"timeZone,omitempty"`
	Canceled     bool         `yaml:"canceled,omitempty"`
}

type calendarDayDoc struct {
	HappeningIDs         []string                           `yaml:"happeningIDs,omitempty"`
	MovedHere            []movedOccurrenceDoc               `yaml:"movedHere,omitempty"`
	HappeningAdjustments map[string]*happeningAdjustmentDoc `yaml:"happeningAdjustments,omitempty"`
}

func buildHappeningDoc(data map[string]any, includeAssetLinks bool) (happeningDoc, []string) {
	candidates := dedupSortedStrings(readStringSlice(data, "participantIDs"))
	doc := happeningDoc{
		Type:        readString(data, "type"),
		Kind:        readString(data, "kind"),
		Status:      readString(data, "status"),
		Title:       readString(data, "title"),
		Summary:     readString(data, "summary"),
		Description: readString(data, "description"),
		Slots:       extractSlots(readMap(data, "slots"), includeAssetLinks),
		Dates:       readStringSlice(data, "dates"),
		DateMin:     readString(data, "dateMin"),
		DateMax:     readString(data, "dateMax"),
		Prices:      extractHappeningPrices(data["prices"]),
		Tags:        readStringSlice(data, "tags"),
		Related:     extractRelated(readMap(data, "related"), includeAssetLinks),
		Canceled:    extractCancellation(readMap(data, "canceled")),
		Adjustments: extractHappeningAdjustment(readMap(data, "adjustments"), includeAssetLinks),
	}
	return doc, candidates
}

func buildCalendarDayDoc(data map[string]any, includeAssetLinks bool) calendarDayDoc {
	var adjMap map[string]*happeningAdjustmentDoc
	if raw := readMap(data, "happeningAdjustments"); len(raw) > 0 {
		adjMap = make(map[string]*happeningAdjustmentDoc)
		for hid, v := range raw {
			if adj := extractHappeningAdjustment(asMap(v), includeAssetLinks); adj != nil {
				adjMap[hid] = adj
			}
		}
		if len(adjMap) == 0 {
			adjMap = nil
		}
	}
	return calendarDayDoc{
		HappeningIDs:         readStringSlice(data, "happeningIDs"),
		MovedHere:            extractMovedOccurrences(data["movedHere"]),
		HappeningAdjustments: adjMap,
	}
}

func extractDateTime(m map[string]any) *dateTimeDoc {
	if len(m) == 0 {
		return nil
	}
	dt := &dateTimeDoc{
		Date: readString(m, "date"),
		Time: readString(m, "time"),
	}
	if *dt == (dateTimeDoc{}) {
		return nil
	}
	return dt
}

func extractMoney(m map[string]any) *moneyDoc {
	if len(m) == 0 {
		return nil
	}
	v, _ := readFloat64(m["value"])
	md := &moneyDoc{
		Currency: readString(m, "currency"),
		Value:    v,
	}
	if md.Currency == "" && md.Value == 0 {
		return nil
	}
	return md
}

func extractSlotPricing(m map[string]any) *slotPaymentTermsDoc {
	if len(m) == 0 {
		return nil
	}
	p := &slotPaymentTermsDoc{
		PerAsset:  extractMoney(readMap(m, "perAsset")),
		PerPerson: extractMoney(readMap(m, "perPerson")),
		Prepay:    readString(m, "prepay"),
		Deadline:  readTimeRFC3339(m["deadline"]),
	}
	if p.PerAsset == nil && p.PerPerson == nil && p.Prepay == "" && p.Deadline == "" {
		return nil
	}
	return p
}

func extractLocations(raw any) []locationDoc {
	items := asMapSlice(raw)
	if len(items) == 0 {
		return nil
	}
	out := make([]locationDoc, 0, len(items))
	for _, m := range items {
		// dbo4calendarius.Location has no firestore tags, so Go writes Type/Title
		// while JSON/TS writers may use lowercase type/title.
		typ := firstNonEmpty(readString(m, "type"), readString(m, "Type"))
		title := firstNonEmpty(readString(m, "title"), readString(m, "Title"))
		if typ == "" && title == "" {
			continue
		}
		out = append(out, locationDoc{Type: typ, Title: title})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractSlot(m map[string]any, includeAssetLinks bool) *happeningSlotDoc {
	if len(m) == 0 {
		return nil
	}
	s := &happeningSlotDoc{
		Repeats:           readString(m, "repeats"),
		Start:             extractDateTime(readMap(m, "start")),
		End:               extractDateTime(readMap(m, "end")),
		DurationInMinutes: readInt(m, "durationInMinutes"),
		TimeZone:          readString(m, "timeZone"),
		UTCOffset:         readString(m, "utcOffset"),
		EndUTCOffset:      readString(m, "endUTCOffset"),
		Weekdays:          readStringSlice(m, "weekdays"),
		Weeks:             readIntSlice(m, "weeks"),
		Locations:         extractLocations(m["locations"]),
		Pricing:           extractSlotPricing(readMap(m, "pricing")),
		Related:           extractRelated(readMap(m, "related"), includeAssetLinks),
	}
	if s.Repeats == "" && s.Start == nil && s.End == nil && s.DurationInMinutes == 0 &&
		s.TimeZone == "" && s.UTCOffset == "" && s.EndUTCOffset == "" &&
		len(s.Weekdays) == 0 && len(s.Weeks) == 0 && len(s.Locations) == 0 &&
		s.Pricing == nil && len(s.Related) == 0 {
		return nil
	}
	return s
}

func extractSlots(m map[string]any, includeAssetLinks bool) map[string]*happeningSlotDoc {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]*happeningSlotDoc, len(m))
	for id, raw := range m {
		if slot := extractSlot(asMap(raw), includeAssetLinks); slot != nil {
			out[id] = slot
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractHappeningPrices(raw any) []happeningPriceDoc {
	items := asMapSlice(raw)
	if len(items) == 0 {
		return nil
	}
	out := make([]happeningPriceDoc, 0, len(items))
	for _, m := range items {
		var term *priceTermDoc
		if tm := readMap(m, "term"); len(tm) > 0 {
			t := &priceTermDoc{
				Unit:   readString(tm, "unit"),
				Length: readInt(tm, "length"),
			}
			if *t != (priceTermDoc{}) {
				term = t
			}
		}
		p := happeningPriceDoc{
			ID:              readString(m, "id"),
			Term:            term,
			Amount:          extractMoney(readMap(m, "amount")),
			ExpenseQuantity: readInt(m, "expenseQuantity"),
		}
		if p.ID == "" && p.Term == nil && p.Amount == nil && p.ExpenseQuantity == 0 {
			continue
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func extractCancellation(m map[string]any) *cancellationDoc {
	if len(m) == 0 {
		return nil
	}
	c := &cancellationDoc{
		At:     readTimeRFC3339(m["at"]),
		Reason: readString(m, "reason"),
	}
	if *c == (cancellationDoc{}) {
		return nil
	}
	return c
}

func extractHappeningAdjustment(m map[string]any, includeAssetLinks bool) *happeningAdjustmentDoc {
	slotsRaw := readMap(m, "slots")
	if len(slotsRaw) == 0 {
		return nil
	}
	slots := make(map[string]*slotAdjustmentDoc)
	for slotID, raw := range slotsRaw {
		sm := asMap(raw)
		sa := &slotAdjustmentDoc{
			Adjustment: extractSlot(readMap(sm, "adjustment"), includeAssetLinks),
			Canceled:   extractCancellation(readMap(sm, "canceled")),
		}
		if sa.Adjustment != nil || sa.Canceled != nil {
			slots[slotID] = sa
		}
	}
	if len(slots) == 0 {
		return nil
	}
	return &happeningAdjustmentDoc{Slots: slots}
}

func extractMovedOccurrences(raw any) []movedOccurrenceDoc {
	items := asMapSlice(raw)
	if len(items) == 0 {
		return nil
	}
	out := make([]movedOccurrenceDoc, 0, len(items))
	for _, m := range items {
		mo := movedOccurrenceDoc{
			HappeningID:  readString(m, "happeningID"),
			SlotID:       readString(m, "slotID"),
			OriginalDate: readString(m, "originalDate"),
			Start:        extractDateTime(readMap(m, "start")),
			End:          extractDateTime(readMap(m, "end")),
			TimeZone:     readString(m, "timeZone"),
			Canceled:     readBool(m, "canceled"),
		}
		if mo.HappeningID == "" && mo.SlotID == "" && mo.OriginalDate == "" && mo.Start == nil && mo.End == nil {
			continue
		}
		out = append(out, mo)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// --- Asset ---

type assetDoc struct {
	Name              string         `yaml:"name,omitempty"`
	Description       string         `yaml:"description,omitempty"`
	Category          string         `yaml:"category,omitempty"`
	Type              string         `yaml:"type,omitempty"`
	Status            string         `yaml:"status,omitempty"`
	Condition         string         `yaml:"condition,omitempty"`
	Notes             string         `yaml:"notes,omitempty"`
	Location          string         `yaml:"location,omitempty"`
	Tags              []string       `yaml:"tags,omitempty"`
	AcquisitionDate   string         `yaml:"acquisitionDate,omitempty"`
	YearOfBuild       int            `yaml:"yearOfBuild,omitempty"`
	DateOfBuild       string         `yaml:"dateOfBuild,omitempty"`
	DateOfPurchase    string         `yaml:"dateOfPurchase,omitempty"`
	DateInsuredTill   string         `yaml:"dateInsuredTill,omitempty"`
	DateCertifiedTill string         `yaml:"dateCertifiedTill,omitempty"`
	PurchasePrice     *moneyDoc      `yaml:"purchasePrice,omitempty"`
	EstimatedValue    *moneyDoc      `yaml:"estimatedValue,omitempty"`
	GroupID           string         `yaml:"groupID,omitempty"`
	ParentAssetID     string         `yaml:"parentAssetID,omitempty"`
	SameAssetID       string         `yaml:"sameAssetID,omitempty"`
	RelatedAs         string         `yaml:"relatedAs,omitempty"`
	Extra             *assetExtraDoc `yaml:"extra,omitempty"`
}

type assetExtraDoc struct {
	Make              string    `yaml:"make,omitempty"`
	Model             string    `yaml:"model,omitempty"`
	RegNumber         string    `yaml:"regNumber,omitempty"`
	NCTExpires        string    `yaml:"nctExpires,omitempty"`
	TaxExpires        string    `yaml:"taxExpires,omitempty"`
	NextServiceDue    string    `yaml:"nextServiceDue,omitempty"`
	WarrantyExpiresOn string    `yaml:"warrantyExpiresOn,omitempty"`
	InstalledOn       string    `yaml:"installedOn,omitempty"`
	IssuedOn          string    `yaml:"issuedOn,omitempty"`
	EffectiveFrom     string    `yaml:"effectiveFrom,omitempty"`
	ExpiresOn         string    `yaml:"expiresOn,omitempty"`
	RenewalDate       string    `yaml:"renewalDate,omitempty"`
	ContractEndsOn    string    `yaml:"contractEndsOn,omitempty"`
	AppraisalDate     string    `yaml:"appraisalDate,omitempty"`
	CoversAssetID     string    `yaml:"coversAssetID,omitempty"`
	InsuredAssetID    string    `yaml:"insuredAssetID,omitempty"`
	RentPrice         *moneyDoc `yaml:"rent_price,omitempty"`
	MonthlyCost       *moneyDoc `yaml:"monthlyCost,omitempty"`
	RenewalCost       *moneyDoc `yaml:"renewalCost,omitempty"`
	AppraisedValue    *moneyDoc `yaml:"appraisedValue,omitempty"`
	InsuredValue      *moneyDoc `yaml:"insuredValue,omitempty"`
}

// buildAssetDoc drops IDs of other assets unless includeAssetLinks, because in a
// shared Space they could point to a private asset.
func buildAssetDoc(data map[string]any, includeAssetLinks bool) assetDoc {
	category := readString(data, "category")
	extraType := readString(data, "extraType")
	isVehicle := category != "document" && (extraType == "vehicle" || (extraType == "" && (category == "vehicles" || category == "vehicle")))
	doc := assetDoc{
		Name:              readString(data, "name"),
		Description:       readString(data, "description"),
		Category:          category,
		Type:              readString(data, "type"),
		Status:            readString(data, "status"),
		Condition:         readString(data, "condition"),
		Notes:             readString(data, "notes"),
		Location:          readString(data, "location"),
		Tags:              readStringSlice(data, "tags"),
		AcquisitionDate:   readTimeRFC3339(data["acquisitionDate"]),
		YearOfBuild:       readInt(data, "yearOfBuild"),
		DateOfBuild:       readString(data, "dateOfBuild"),
		DateOfPurchase:    readString(data, "dateOfPurchase"),
		DateInsuredTill:   readString(data, "dateInsuredTill"),
		DateCertifiedTill: readString(data, "dateCertifiedTill"),
		PurchasePrice:     extractMoney(readMap(data, "purchasePrice")),
		EstimatedValue:    extractMoney(readMap(data, "estimatedValue")),
		GroupID:           readString(data, "groupID"),
		Extra:             extractAssetExtra(readMap(data, "extra"), isVehicle, includeAssetLinks),
	}
	if includeAssetLinks {
		doc.ParentAssetID = readString(data, "parentAssetID")
		doc.SameAssetID = readString(data, "sameAssetID")
		doc.RelatedAs = readString(data, "relatedAs")
	}
	return doc
}

func extractAssetExtra(m map[string]any, isVehicle, includeAssetLinks bool) *assetExtraDoc {
	if len(m) == 0 {
		return nil
	}
	ex := &assetExtraDoc{
		Make:              readString(m, "make"),
		Model:             readString(m, "model"),
		NCTExpires:        readString(m, "nctExpires"),
		TaxExpires:        readString(m, "taxExpires"),
		NextServiceDue:    readString(m, "nextServiceDue"),
		WarrantyExpiresOn: readString(m, "warrantyExpiresOn"),
		InstalledOn:       readString(m, "installedOn"),
		IssuedOn:          readString(m, "issuedOn"),
		EffectiveFrom:     readString(m, "effectiveFrom"),
		ExpiresOn:         readString(m, "expiresOn"),
		RenewalDate:       readString(m, "renewalDate"),
		ContractEndsOn:    readString(m, "contractEndsOn"),
		AppraisalDate:     readString(m, "appraisalDate"),
		RentPrice:         extractMoney(readMap(m, "rent_price")),
		MonthlyCost:       extractMoney(readMap(m, "monthlyCost")),
		RenewalCost:       extractMoney(readMap(m, "renewalCost")),
		AppraisedValue:    extractMoney(readMap(m, "appraisedValue")),
		InsuredValue:      extractMoney(readMap(m, "insuredValue")),
	}
	if includeAssetLinks {
		ex.CoversAssetID = readString(m, "coversAssetID")
		ex.InsuredAssetID = readString(m, "insuredAssetID")
	}
	// Document extras store the document number in the legacy regNumber field,
	// so regNumber is allowed strictly for vehicles.
	if isVehicle {
		ex.RegNumber = readString(m, "regNumber")
	}
	if *ex == (assetExtraDoc{}) {
		return nil
	}
	return ex
}

// --- List ---

type listDoc struct {
	Type  string        `yaml:"type,omitempty"`
	Title string        `yaml:"title,omitempty"`
	Emoji string        `yaml:"emoji,omitempty"`
	Items []listItemDoc `yaml:"items,omitempty"`
}

type listItemDoc struct {
	Title                 string  `yaml:"title,omitempty"`
	Status                string  `yaml:"status,omitempty"`
	Quantity              float64 `yaml:"quantity,omitempty"`
	Unit                  string  `yaml:"unit,omitempty"`
	Currency              string  `yaml:"currency,omitempty"`
	RegularUnitPriceMinor *int64  `yaml:"regularUnitPriceMinor,omitempty"`
	TmdbID                int     `yaml:"tmdbID,omitempty"`
	Year                  int     `yaml:"year,omitempty"`
}

func buildListDoc(data map[string]any) listDoc {
	return listDoc{
		Type:  readString(data, "type"),
		Title: readString(data, "title"),
		Emoji: readString(data, "emoji"),
		Items: extractListItems(data["items"]),
	}
}

func extractListItems(raw any) []listItemDoc {
	items := asMapSlice(raw)
	if len(items) == 0 {
		return nil
	}
	out := make([]listItemDoc, 0, len(items))
	for _, m := range items {
		qty, _ := readFloat64(m["quantity"])
		item := listItemDoc{
			Title:                 readString(m, "title"),
			Status:                readString(m, "status"),
			Quantity:              qty,
			Unit:                  readString(m, "unit"),
			Currency:              readString(m, "currency"),
			RegularUnitPriceMinor: readInt64Ptr(m["regularUnitPriceMinor"]),
			TmdbID:                readInt(m, "tmdbID"),
			Year:                  readInt(m, "year"),
		}
		if item.Title == "" && item.Status == "" && item.Quantity == 0 && item.Unit == "" &&
			item.Currency == "" && item.RegularUnitPriceMinor == nil && item.TmdbID == 0 && item.Year == 0 {
			continue
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// --- Typed extraction helpers for untrusted map[string]any inputs ---

func readString(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func readBool(m map[string]any, key string) bool {
	b, _ := m[key].(bool)
	return b
}

func readMap(m map[string]any, key string) map[string]any {
	return asMap(m[key])
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asMapSlice(v any) []map[string]any {
	switch s := v.(type) {
	case []map[string]any:
		return s
	case []any:
		out := make([]map[string]any, 0, len(s))
		for _, elem := range s {
			if m, ok := elem.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func readStringSlice(m map[string]any, key string) []string {
	switch s := m[key].(type) {
	case []string:
		var out []string
		for _, v := range s {
			if v != "" {
				out = append(out, v)
			}
		}
		return out
	case []any:
		var out []string
		for _, elem := range s {
			if v, ok := elem.(string); ok && v != "" {
				out = append(out, v)
			}
		}
		return out
	default:
		return nil
	}
}

func readIntSlice(m map[string]any, key string) []int {
	raw, ok := m[key].([]any)
	if !ok {
		if ints, ok := m[key].([]int); ok && len(ints) > 0 {
			return slices.Clone(ints)
		}
		return nil
	}
	var out []int
	for _, elem := range raw {
		if n, ok := toInt64(elem); ok {
			out = append(out, int(n))
		}
	}
	return out
}

func readInt(m map[string]any, key string) int {
	n, _ := toInt64(m[key])
	return int(n)
}

func readInt64Ptr(v any) *int64 {
	if p, ok := v.(*int64); ok && p != nil {
		val := *p
		return &val
	}
	if n, ok := toInt64(v); ok {
		return &n
	}
	return nil
}

func toInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	default:
		return 0, false
	}
}

func readFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func readTimeRFC3339(v any) string {
	switch t := v.(type) {
	case time.Time:
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	case *time.Time:
		if t == nil || t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339)
	case string:
		if t == "" {
			return ""
		}
		if parsed, err := time.Parse(time.RFC3339Nano, t); err == nil {
			return parsed.UTC().Format(time.RFC3339)
		}
		return t
	default:
		return ""
	}
}

func sortedNonEmptyKeys(m map[string]any) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		if k != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return nil
	}
	return keys
}

func dedupSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := slices.Clone(in)
	sort.Strings(out)
	return slices.Compact(out)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
