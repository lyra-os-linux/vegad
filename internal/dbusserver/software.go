package dbusserver

import (
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/lyraos/vegad/internal/distro"
	"github.com/lyraos/vegad/internal/profile"
)

// SoftwareService backs org.lyraos.Vega1.Software: unified search/install/update across the distro's package manager
// ("Oficial", via distro.PackageBackend) and Flathub. Long transactions run
// in a goroutine and report progress via the
// TransactionProgress/TransactionFinished signals instead of the caller
// polling.
type SoftwareService struct {
	activity        *Activity
	conn            *dbus.Conn
	provider        distro.Provider
	profile         profile.Profile
	nextTxID        atomic.Uint32
	nativeUpdatesMu sync.Mutex
	nativeUpdatesAt time.Time
	nativeUpdates   []PackageRef
	updatesMu       sync.Mutex
	updatesAt       time.Time
	updatesScope    string
	updatesStamp    string
	updates         []PackageRef
	updateCheckMu   sync.Mutex
	updateChecking  bool
	queryCache      *queryCache
}

const nativeUpdateCacheTTL = 5 * time.Minute

// cachedNativeUpdates reads the native pending updates through the shared
// cache, shelling out to the package manager only when it has expired. Both
// ListUpdates and ListNativeUpdates go through here so the dashboard and the
// Updates tab never pay for the same answer twice; refreshed reports whether
// this call was the one that repopulated it.
func (s *SoftwareService) cachedNativeUpdates() (packages []PackageRef, refreshed bool, err error) {
	s.nativeUpdatesMu.Lock()
	defer s.nativeUpdatesMu.Unlock()
	if !s.nativeUpdatesAt.IsZero() && time.Since(s.nativeUpdatesAt) < nativeUpdateCacheTTL {
		return append([]PackageRef(nil), s.nativeUpdates...), false, nil
	}
	updates, err := s.provider.Package().ListUpdates()
	if err != nil {
		return nil, false, explainFirstUpdateLock(err)
	}
	s.nativeUpdates = append([]PackageRef(nil), updates...)
	s.nativeUpdatesAt = time.Now()
	return append([]PackageRef(nil), updates...), true, nil
}

// flatpakScopeKey identifies whose --user Flatpak installation fed a cached
// merged list. The system scope alone answers to "", so a list built for one
// desktop user is never handed to another.
func flatpakScopeKey(u *desktopUser) string {
	if u == nil {
		return ""
	}
	return fmt.Sprintf("%d", u.Uid)
}

// invalidateThenListUpdates drops the caches now that SyncDatabase has pulled
// new metadata — anything cached before it was computed against the old
// repository state — and then reads the fresh list.
func (s *SoftwareService) invalidateThenListUpdates() ([]PackageRef, error) {
	s.invalidateUpdateCaches()
	return s.provider.Package().ListUpdates()
}

// invalidateUpdateCaches drops both cached lists so the next reader shells
// out again. Anything that can change what is pending — a finished
// transaction, a repository toggle, a database sync — must call this, or the
// Updates tab keeps showing packages that are already installed.
func (s *SoftwareService) invalidateUpdateCaches() {
	if s.queryCache != nil {
		s.queryCache.invalidate()
	}
	s.nativeUpdatesMu.Lock()
	s.nativeUpdatesAt = time.Time{}
	s.nativeUpdates = nil
	s.nativeUpdatesMu.Unlock()

	s.updatesMu.Lock()
	s.updatesAt = time.Time{}
	s.updatesScope = ""
	s.updates = nil
	s.updatesMu.Unlock()
}

func capabilityUnavailable(capability string) *dbus.Error {
	return dbus.NewError(BusName+".Error.CapabilityUnavailable", []interface{}{fmt.Sprintf("capacidade %s indisponível no perfil ativo", capability)})
}

// flatpakBinary is a variable so tests can point it at a fixture.
var flatpakBinary = "/usr/bin/flatpak"

// flatpakEnabled reports whether Flatpak takes part in the Software
// listings. Flatpak is optional on the desktop: Lyra OS 16.1 installs it only
// when the administrator enables it in Vega (parental controls). Without the
// binary, Flatpak is absent from search, installed and update lists instead of
// failing them, and the RPM results are still returned.
func (s *SoftwareService) flatpakEnabled() bool {
	if s.profile != profile.Desktop {
		return false
	}
	_, err := os.Stat(flatpakBinary)
	return err == nil
}

// PackageRef identifies a package within one origin ("official", "flathub")
// so the UI can dedupe the same app found across origins.
type PackageRef = distro.PackageRef

// PackageDetails is the expanded view of a single package shown in the
// detail panel (issue #8) — unlike PackageRef, fetching this touches the
// network, so it's only requested on demand, never as part of a list.
type PackageDetails = distro.PackageDetails

// PackageManagerName reports the active distro's official package manager
// label ("Pacman", "Zypper", ...) so the UI doesn't have to hardcode one —
// read-only, no polkit gate needed.
func (s *SoftwareService) PackageManagerName() (string, *dbus.Error) {
	s.activity.Touch()
	return s.provider.Package().Name(), nil
}

// GetPackageDetails fetches the expanded metadata for one package — read-only
// (no polkit gate needed), same as Search/ListUpdates.
func (s *SoftwareService) GetPackageDetails(sender dbus.Sender, origin, id string) (PackageDetails, *dbus.Error) {
	s.activity.Touch()

	var (
		details PackageDetails
		err     error
	)
	switch origin {
	case "official":
		details, err = s.provider.Package().GetDetails(id)
		if err != nil {
			return PackageDetails{}, packageQueryError(err)
		}
	case "flathub":
		if !s.flatpakEnabled() {
			return PackageDetails{}, capabilityUnavailable("flatpak")
		}
		u := desktopUserOrNil(s.conn, sender, "GetPackageDetails")
		details, err = fetchFlatpakDetails(id, u)
	default:
		return PackageDetails{}, dbus.MakeFailedError(fmt.Errorf("origem desconhecida: %s", origin))
	}
	if err != nil {
		return PackageDetails{}, dbus.MakeFailedError(err)
	}
	return details, nil
}

// Search queries the distro's local package sync databases and Flathub,
// merging both into one flat list — deduplication across origins
// is the UI's job, so it can offer the origin picker
// on the card.
func (s *SoftwareService) Search(sender dbus.Sender, query string) ([]PackageRef, *dbus.Error) {
	s.activity.Touch()

	var results []PackageRef

	official, err := s.provider.Package().Search(query)
	if err != nil {
		return nil, packageQueryError(err)
	}
	results = append(results, official...)

	if s.flatpakEnabled() {
		u := desktopUserOrNil(s.conn, sender, "Search")
		flathub, err := searchFlatpak(query, u)
		if err != nil {
			return nil, dbus.MakeFailedError(err)
		}
		results = append(results, flathub...)
	}

	return results, nil
}

// SearchNative is the server-client variant: it never resolves a desktop
// user and never invokes Flatpak, even if the host runs the desktop profile.
func (s *SoftwareService) SearchNative(query string) ([]PackageRef, *dbus.Error) {
	s.activity.Touch()
	results, err := s.provider.Package().Search(query)
	if err != nil {
		return nil, packageQueryError(err)
	}
	return results, nil
}

// startTransaction allocates a transaction id and runs work in the
// background, translating its outcome into TransactionFinished. work
// receives a report func wired to TransactionProgress and a pkgReport func
// wired to PackageProgress (only Install/Remove/UpdateAll's zypper path
// actually calls the latter — every other flow just ignores it). why
// identifies the operation to systemd-logind for the duration of work, so a
// shutdown request doesn't cut a package transaction short (see
// withShutdownInhibit).
func (s *SoftwareService) startTransaction(why string, work func(report progressFunc, pkgReport packageProgressFunc) error) (uint32, *dbus.Error) {
	release, busy := operations.beginTransaction()
	if busy != nil {
		return 0, busy
	}
	done, ok := s.activity.begin()
	if !ok {
		release()
		return 0, shuttingDownError()
	}
	txID := s.nextTxID.Add(1)
	report := func(percent uint32, message string) {
		if err := s.emitTransactionProgress(txID, percent, message); err != nil {
			log.Printf("vegad: emit TransactionProgress: %v", err)
		}
		_ = s.emitTransactionConsoleLine(txID, "event", sanitizeSoftwareConsoleLine(message))
	}
	pkgReport := func(pkg string, phase distro.PackagePhase, percent uint32) {
		if err := s.emitPackageProgress(txID, pkg, phase, percent); err != nil {
			log.Printf("vegad: emit PackageProgress: %v", err)
		}
		line := fmt.Sprintf("zypper: %s %s %d%%", phase, pkg, percent)
		_ = s.emitTransactionConsoleLine(txID, "stdout", sanitizeSoftwareConsoleLine(line))
	}
	go func() {
		defer done()
		defer release()
		err := explainFirstUpdateLock(withShutdownInhibit(why, func() error { return work(report, pkgReport) }))
		// Every transaction funnels through here, and any of them can change
		// what is still pending — drop the cached lists before the UI reacts
		// to TransactionFinished and re-reads them.
		s.invalidateUpdateCaches()
		success := err == nil
		message := "Concluído"
		if err != nil {
			message = err.Error()
			log.Printf("vegad: transação %d (%s) falhou: %v", txID, why, err)
		}
		if emitErr := s.emitTransactionFinished(txID, success, message); emitErr != nil {
			log.Printf("vegad: emit TransactionFinished: %v", emitErr)
		}
	}()
	return txID, nil
}

func (s *SoftwareService) Install(sender dbus.Sender, origin, id string) (uint32, *dbus.Error) {
	s.activity.Touch()
	if origin == "flathub" && !s.flatpakEnabled() {
		return 0, capabilityUnavailable("flatpak")
	}
	switch origin {
	case "official":
		if err := requireFirstUpdateIdle(); err != nil {
			return 0, err
		}
		if err := requirePolkit(sender, "org.lyraos.vega.software.install"); err != nil {
			return 0, err
		}
	case "flathub":
		if err := validateFlatpakAppID(id); err != nil {
			return 0, dbus.MakeFailedError(err)
		}
		if err := requirePolkit(sender, "org.lyraos.vega.software.install"); err != nil {
			return 0, err
		}
	default:
		return 0, dbus.MakeFailedError(fmt.Errorf("origem desconhecida: %s", origin))
	}

	switch origin {
	case "official":
		return s.startTransaction("Instalação oficial: "+id, func(report progressFunc, pkgReport packageProgressFunc) error {
			return withSnapshots("Instalação oficial: "+id, func() error {
				return s.provider.Package().Install(id, report, pkgReport)
			})
		})
	case "flathub":
		return s.startTransaction("Instalação Flathub: "+id, func(report progressFunc, _ packageProgressFunc) error { return installFlatpak(id, report) })
	default:
		return 0, dbus.MakeFailedError(fmt.Errorf("origem desconhecida: %s", origin))
	}
}

func (s *SoftwareService) Remove(sender dbus.Sender, origin, id string) (uint32, *dbus.Error) {
	s.activity.Touch()
	if origin == "flathub" && !s.flatpakEnabled() {
		return 0, capabilityUnavailable("flatpak")
	}
	switch origin {
	case "official":
		if err := requireFirstUpdateIdle(); err != nil {
			return 0, err
		}
		if err := requirePolkit(sender, "org.lyraos.vega.software.remove"); err != nil {
			return 0, err
		}
	case "flathub":
		if err := validateFlatpakAppID(id); err != nil {
			return 0, dbus.MakeFailedError(err)
		}
	default:
		return 0, dbus.MakeFailedError(fmt.Errorf("origem desconhecida: %s", origin))
	}
	switch origin {
	case "official":
		return s.startTransaction("Remoção oficial: "+id, func(report progressFunc, pkgReport packageProgressFunc) error {
			return withSnapshots("Remoção oficial: "+id, func() error {
				return s.provider.Package().Remove(id, report, pkgReport)
			})
		})
	case "flathub":
		u, err := resolveDesktopUser(s.conn, sender)
		if err != nil {
			return 0, dbus.MakeFailedError(err)
		}
		scope := "system"
		apps, err := flatpakInstalledApps(u)
		if err != nil {
			return 0, dbus.MakeFailedError(err)
		}
		if app, ok := apps[id]; ok {
			scope = app.Scope
		}
		if scope == "system" {
			// Ação própria (auth_admin_keep), como a app-uninstall do
			// Flatpak; pacotes do sistema continuam em software.remove.
			if err := requirePolkit(sender, "org.lyraos.vega.software.remove-flatpak"); err != nil {
				return 0, err
			}
		}
		return s.startTransaction("Remoção Flathub: "+id, func(report progressFunc, _ packageProgressFunc) error { return removeFlatpak(id, scope, u, report) })
	default:
		return 0, dbus.MakeFailedError(fmt.Errorf("origem desconhecida: %s", origin))
	}
}

// ListUpdates merges pending updates from the distro's package manager and
// Flatpak into one list.
func (s *SoftwareService) ListUpdates(sender dbus.Sender) ([]PackageRef, *dbus.Error) {
	s.activity.Touch()
	if !s.flatpakEnabled() {
		updates, _, err := s.cachedNativeUpdates()
		if err != nil {
			return nil, dbus.MakeFailedError(err)
		}
		return updates, nil
	}
	u := desktopUserOrNil(s.conn, sender, "ListUpdates")
	scope := flatpakScopeKey(u)

	// The Updates tab re-reads this on every click and the dashboard reads
	// it again at startup, but the answer only changes when a transaction
	// runs (see invalidateUpdateCaches) — so serve repeats from the cache
	// instead of shelling out to zypper and flatpak each time. The lookup
	// happens inside the lock, so callers arriving during a refresh wait for
	// it and then read its result rather than starting a second one.
	home := ""
	if u != nil {
		home = u.HomeDir
	}
	stamp := flatpakStamp(home)
	s.updatesMu.Lock()
	defer s.updatesMu.Unlock()
	if !s.updatesAt.IsZero() && s.updatesScope == scope && s.updatesStamp == stamp &&
		time.Since(s.updatesAt) < nativeUpdateCacheTTL {
		return append([]PackageRef(nil), s.updates...), nil
	}

	// Official and Flathub updates come from entirely separate subprocesses
	// (zypper/pacman vs. flatpak) — run them concurrently rather than
	// paying their combined latency in sequence, since this sits directly
	// in the dashboard's startup path.
	var official, flathub []PackageRef
	var officialErr, flathubErr error

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		official, _, officialErr = s.cachedNativeUpdates()
	}()
	go func() {
		defer wg.Done()
		flathub, flathubErr = listFlatpakUpdates(u)
	}()
	wg.Wait()

	if officialErr != nil {
		return nil, dbus.MakeFailedError(officialErr)
	}
	if flathubErr != nil {
		// Flatpak is an auxiliary source on desktop systems. A broken or
		// temporarily unavailable Flatpak setup must not hide valid native
		// updates or turn a completed zypper transaction into an apparent
		// failure during the UI refresh that follows it.
		log.Printf("vegad: consultar atualizações Flatpak: %v", flathubErr)
	}

	results := append([]PackageRef{}, official...)
	results = append(results, flathub...)
	s.updates = append([]PackageRef(nil), results...)
	s.updatesAt = time.Now()
	s.updatesScope = scope
	s.updatesStamp = stamp
	return results, nil
}

func (s *SoftwareService) ListNativeUpdates() ([]PackageRef, *dbus.Error) {
	s.activity.Touch()
	updates, _, err := s.cachedNativeUpdates()
	if err != nil {
		return nil, dbus.MakeFailedError(err)
	}
	// A public query never writes the privileged shared update state. The
	// scheduled/explicit metadata refresh owns that state and its timestamp.
	return updates, nil
}

func (s *SoftwareService) GetUpdateStatus() (UpdateStatus, *dbus.Error) {
	s.activity.Touch()
	status, err := readUpdateStatus(updateStatePath())
	if os.IsNotExist(err) {
		return UpdateStatus{Profile: string(s.profile)}, nil
	}
	if err != nil {
		return UpdateStatus{}, dbus.MakeFailedError(err)
	}
	return status, nil
}

// RequestUpdateCheck returns immediately with the cached state. When that
// state is stale it starts one background refresh; concurrent administrative
// logins share the same refresh instead of synchronizing repositories once
// per client.
func (s *SoftwareService) RequestUpdateCheck() (UpdateStatus, *dbus.Error) {
	s.activity.Touch()
	status, err := readUpdateStatus(updateStatePath())
	if err != nil && !os.IsNotExist(err) {
		return UpdateStatus{}, dbus.MakeFailedError(err)
	}
	if status.Profile == "" {
		status.Profile = string(s.profile)
	}
	checkedAt, parseErr := time.Parse(time.RFC3339, status.CheckedAt)
	stale := parseErr != nil || time.Since(checkedAt) >= nativeUpdateCacheTTL

	s.updateCheckMu.Lock()
	if stale && !s.updateChecking {
		s.updateChecking = true
		status.InProgress = true
		status.Error = ""
		_ = persistUpdateStatus(updateStatePath(), status)
		go s.refreshUpdateStatus()
	} else if s.updateChecking {
		status.InProgress = true
	}
	s.updateCheckMu.Unlock()
	return status, nil
}

func (s *SoftwareService) refreshUpdateStatus() {
	status := UpdateStatus{
		CheckedAt:  time.Now().UTC().Format(time.RFC3339),
		Profile:    string(s.profile),
		InProgress: true,
	}
	// The Flatpak probe shares no lock with zypper and does not depend on
	// SyncDatabase, so it covers the whole native sync+list rather than
	// starting after it. The goroutine writes flatpaks/flatpakErr, so it is
	// joined before either is read.
	var flatpaks []PackageRef
	var flatpakErr error
	var wg sync.WaitGroup
	if s.profile == profile.Desktop {
		wg.Add(1)
		go func() {
			defer wg.Done()
			flatpaks, flatpakErr = listFlatpakUpdates(nil)
		}()
	}

	var nativeErr error
	var updates []PackageRef
	if nativeErr = s.provider.Package().SyncDatabase(); nativeErr == nil {
		updates, nativeErr = s.invalidateThenListUpdates()
	}
	nativeErr = explainFirstUpdateLock(nativeErr)
	wg.Wait()

	if nativeErr == nil {
		status.NativeCount = uint32(len(updates))
		status.TotalCount = status.NativeCount
	}
	// Same rule as ListUpdates: each source records its own failure without
	// throwing away what the other one found.
	if flatpakErr != nil {
		log.Printf("vegad: consultar atualizações Flatpak: %v", flatpakErr)
	}
	status.FlatpakCount = uint32(len(flatpaks))
	status.TotalCount += status.FlatpakCount
	if err := errors.Join(nativeErr, flatpakErr); err != nil {
		status.Error = err.Error()
	}
	status.InProgress = false
	previous, _ := readUpdateStatus(updateStatePath())
	if err := persistUpdateStatus(updateStatePath(), status); err != nil {
		log.Printf("vegad: persistir estado solicitado no login: %v", err)
	}
	s.updateCheckMu.Lock()
	s.updateChecking = false
	s.updateCheckMu.Unlock()
	if s.conn != nil && updateStatusChanged(previous, status) {
		if err := s.conn.Emit(ObjectPath, BusName+".Software.UpdateStateChanged", status); err != nil {
			log.Printf("vegad: emitir mudança do estado de atualizações: %v", err)
		}
		if updateResultChanged(previous, status) {
			if err := s.conn.Emit(ObjectPath, BusName+".Software.UpdatesAvailable", status.TotalCount); err != nil {
				log.Printf("vegad: emitir alerta de atualizações: %v", err)
			}
		}
	}
	log.Printf("vegad: consulta administrativa de atualizações concluída perfil=%s total=%d erro=%t", s.profile, status.TotalCount, status.Error != "")
}

// ListInstalled merges locally installed distro packages and system Flatpak
// apps into one read-only list for the software inventory view.
func (s *SoftwareService) ListInstalled(sender dbus.Sender) ([]PackageRef, *dbus.Error) {
	s.activity.Touch()

	if !s.flatpakEnabled() {
		official, err := s.provider.Package().ListInstalled()
		if err != nil {
			return nil, dbus.MakeFailedError(err)
		}
		return official, nil
	}

	// rpm/pacman and flatpak are separate subprocesses sharing no lock, so
	// overlap them the way ListUpdates already does instead of paying both
	// in sequence. desktopUserOrNil needs the sender and is resolved here,
	// before the goroutines start.
	u := desktopUserOrNil(s.conn, sender, "ListInstalled")

	var official, flathub []PackageRef
	var officialErr, flathubErr error

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		official, officialErr = s.provider.Package().ListInstalled()
	}()
	go func() {
		defer wg.Done()
		flathub, flathubErr = listFlatpakInstalled(u)
	}()
	wg.Wait()

	if officialErr != nil {
		return nil, dbus.MakeFailedError(officialErr)
	}
	if flathubErr != nil {
		return nil, dbus.MakeFailedError(flathubErr)
	}

	// Native packages stay ahead of Flatpak ones, the order the previous
	// sequential version produced and the inventory view groups by.
	results := append([]PackageRef{}, official...)
	results = append(results, flathub...)
	return results, nil
}

func (s *SoftwareService) ListNativeInstalled() ([]PackageRef, *dbus.Error) {
	s.activity.Touch()
	packages, err := s.provider.Package().ListInstalled()
	if err != nil {
		return nil, dbus.MakeFailedError(err)
	}
	return packages, nil
}

// UpdateAll runs a full sync+upgrade of the distro's package manager
// followed by a Flatpak update, as a single transaction covering both
// origins.
func (s *SoftwareService) UpdateAll(sender dbus.Sender) (uint32, *dbus.Error) {
	s.activity.Touch()
	if err := requireFirstUpdateIdle(); err != nil {
		return 0, err
	}
	if err := requirePolkit(sender, "org.lyraos.vega.software.update"); err != nil {
		return 0, err
	}
	var u *desktopUser
	if s.flatpakEnabled() {
		u = desktopUserOrNil(s.conn, sender, "UpdateAll")
	}
	return s.startTransaction("Atualização completa", func(report progressFunc, pkgReport packageProgressFunc) error {
		if err := withSnapshots("Atualização completa", func() error {
			return s.provider.Package().UpdateAll(report, pkgReport)
		}); err != nil {
			return err
		}
		if s.flatpakEnabled() {
			return updateAllFlatpak(u, report)
		}
		return nil
	})
}

func (s *SoftwareService) UpdateAllNative(sender dbus.Sender) (uint32, *dbus.Error) {
	s.activity.Touch()
	if err := requireFirstUpdateIdle(); err != nil {
		return 0, err
	}
	if err := requirePolkit(sender, "org.lyraos.vega.software.update"); err != nil {
		return 0, err
	}
	return s.startTransaction("Atualização nativa completa", func(report progressFunc, pkgReport packageProgressFunc) error {
		return withSnapshots("Atualização nativa completa", func() error {
			return s.provider.Package().UpdateAll(report, pkgReport)
		})
	})
}

// UpdatePackage updates a single pending update (see ListUpdates), letting
// the origin's own dependency resolver pull in whatever else that requires,
// instead of running the full UpdateAll.
func (s *SoftwareService) UpdatePackage(sender dbus.Sender, origin, id string) (uint32, *dbus.Error) {
	s.activity.Touch()
	if origin == "flathub" && !s.flatpakEnabled() {
		return 0, capabilityUnavailable("flatpak")
	}
	if origin == "flathub" {
		if err := validateFlatpakAppID(id); err != nil {
			return 0, dbus.MakeFailedError(err)
		}
	}
	if origin == "official" {
		if err := requireFirstUpdateIdle(); err != nil {
			return 0, err
		}
	}
	if err := requirePolkit(sender, "org.lyraos.vega.software.update"); err != nil {
		return 0, err
	}
	switch origin {
	case "official":
		return s.startTransaction("Atualização oficial: "+id, func(report progressFunc, pkgReport packageProgressFunc) error {
			return withSnapshots("Atualização oficial: "+id, func() error {
				return s.provider.Package().UpdatePackage(id, report, pkgReport)
			})
		})
	case "flathub":
		u := desktopUserOrNil(s.conn, sender, "UpdatePackage")
		scope := "system"
		if apps, err := flatpakInstalledApps(u); err == nil {
			if app, ok := apps[id]; ok {
				scope = app.Scope
			}
		}
		return s.startTransaction("Atualização Flathub: "+id, func(report progressFunc, _ packageProgressFunc) error {
			return updateFlatpak(id, scope, u, report)
		})
	default:
		return 0, dbus.MakeFailedError(fmt.Errorf("origem desconhecida: %s", origin))
	}
}

func (s *SoftwareService) ListRepos() ([]distro.RepositoryRef, *dbus.Error) {
	s.activity.Touch()
	repos, err := s.provider.Package().ListRepos()
	if err != nil {
		return nil, packageQueryError(err)
	}
	return repos, nil
}

func (s *SoftwareService) SetRepoEnabled(sender dbus.Sender, repo string, enabled bool) *dbus.Error {
	s.activity.Touch()
	if err := requireFirstUpdateIdle(); err != nil {
		return err
	}
	if err := requirePolkit(sender, "org.lyraos.vega.software.manage-repos"); err != nil {
		return err
	}
	if err := s.provider.Package().SetRepoEnabled(repo, enabled); err != nil {
		return dbus.MakeFailedError(err)
	}
	// Toggling a repository changes which updates are visible, and this path
	// is not a transaction, so it has to drop the caches itself.
	s.invalidateUpdateCaches()
	return nil
}

// ClearCache clears the distro package manager's cache and orphaned Flatpak
// runtimes as a single transaction.
func (s *SoftwareService) ClearCache(sender dbus.Sender) (uint32, *dbus.Error) {
	s.activity.Touch()
	if err := requireFirstUpdateIdle(); err != nil {
		return 0, err
	}
	if err := requirePolkit(sender, "org.lyraos.vega.software.clear-cache"); err != nil {
		return 0, err
	}
	var u *desktopUser
	if s.flatpakEnabled() {
		u = desktopUserOrNil(s.conn, sender, "ClearCache")
	}
	return s.startTransaction("Limpeza de cache", func(report progressFunc, _ packageProgressFunc) error {
		if err := withSnapshots("Limpeza de cache", func() error {
			return s.provider.Package().ClearCache(report)
		}); err != nil {
			return fmt.Errorf("%s: %w", s.provider.Package().Name(), err)
		}
		if s.flatpakEnabled() {
			if err := clearFlatpakCache(u, report); err != nil {
				return fmt.Errorf("flatpak: %w", err)
			}
		}
		return nil
	})
}

func (s *SoftwareService) ClearNativeCache(sender dbus.Sender) (uint32, *dbus.Error) {
	s.activity.Touch()
	if err := requireFirstUpdateIdle(); err != nil {
		return 0, err
	}
	if err := requirePolkit(sender, "org.lyraos.vega.software.clear-cache"); err != nil {
		return 0, err
	}
	return s.startTransaction("Limpeza de cache nativo", func(report progressFunc, _ packageProgressFunc) error {
		return withSnapshots("Limpeza de cache nativo", func() error {
			return s.provider.Package().ClearCache(report)
		})
	})
}

// withSnapshots is best effort for normal package transactions, not a recovery
// prerequisite. Transaction success describes work(), never snapshot availability.
// First-boot repository preparation deliberately does not use this wrapper.
func withSnapshots(action string, work func() error) error {
	return withSnapshotPolicy(action, work, createSnapperSnapshot, log.Printf)
}

func withSnapshotPolicy(action string, work func() error, create func(string, string, ...uint32) (uint32, error), logf func(string, ...interface{})) error {
	preID, preErr := create("pre", action)
	if preErr != nil {
		logf("vegad: snapshot pre indisponível ou falhou (%s); operação continuará sem snapshot pre do Vega: %v", action, preErr)
	} else {
		logf("vegad: snapshot pre criado (%s): %d", action, preID)
	}
	err := work()
	// A post snapshot can describe partial changes even if the operation failed.
	// Never create an unpaired post or report a successful pair after pre failure.
	if preErr == nil {
		if postID, postErr := create("post", action, preID); postErr != nil {
			logf("vegad: snapshot post indisponível ou falhou (%s); par pre/post incompleto (pre %d): %v", action, preID, postErr)
		} else {
			logf("vegad: snapshot post criado (%s): %d", action, postID)
		}
	}
	return err
}

func (s *SoftwareService) emitTransactionProgress(txID uint32, percent uint32, message string) error {
	return s.conn.Emit(ObjectPath, BusName+".Software.TransactionProgress", txID, percent, message)
}

func (s *SoftwareService) emitPackageProgress(txID uint32, pkg string, phase distro.PackagePhase, percent uint32) error {
	return s.conn.Emit(ObjectPath, BusName+".Software.PackageProgress", txID, pkg, string(phase), percent)
}

func (s *SoftwareService) emitTransactionConsoleLine(txID uint32, source, line string) error {
	if line == "" {
		return nil
	}
	return s.conn.Emit(ObjectPath, BusName+".Software.TransactionConsoleLine", txID, source, line)
}

func (s *SoftwareService) emitTransactionFinished(txID uint32, success bool, message string) error {
	return s.conn.Emit(ObjectPath, BusName+".Software.TransactionFinished", txID, success, message)
}

func (s *SoftwareService) emitRepoKeyPending(txID uint32, repo, keyId, fingerprint, userId string) error {
	return s.conn.Emit(ObjectPath, BusName+".Software.RepoKeyPending", txID, repo, keyId, fingerprint, userId)
}

// startTransactionWithID is startTransaction's twin for the one case where
// work needs the transaction id before it finishes: AddRepo/TrustRepoKey
// emit an extra RepoKeyPending signal (tagged with this same txID) when the
// repo's signing key still needs the user's approval, ahead of the
// TransactionFinished that follows either way.
func (s *SoftwareService) startTransactionWithID(why string, work func(txID uint32, report progressFunc) error) (uint32, *dbus.Error) {
	release, busy := operations.beginTransaction()
	if busy != nil {
		return 0, busy
	}
	done, ok := s.activity.begin()
	if !ok {
		release()
		return 0, shuttingDownError()
	}
	txID := s.nextTxID.Add(1)
	report := func(percent uint32, message string) {
		if err := s.emitTransactionProgress(txID, percent, message); err != nil {
			log.Printf("vegad: emit TransactionProgress: %v", err)
		}
	}
	go func() {
		defer done()
		defer release()
		err := explainFirstUpdateLock(withShutdownInhibit(why, func() error { return work(txID, report) }))
		s.invalidateUpdateCaches()
		success := err == nil
		message := "Concluído"
		if err != nil {
			message = err.Error()
			log.Printf("vegad: transação %d (%s) falhou: %v", txID, why, err)
		}
		if emitErr := s.emitTransactionFinished(txID, success, message); emitErr != nil {
			log.Printf("vegad: emit TransactionFinished: %v", emitErr)
		}
	}()
	return txID, nil
}

// AddRepo registers a new repository (name pointing at url) and tries to
// refresh it. When the repo is signed by a key the backend doesn't trust
// yet, the transaction still finishes (success=false) but a RepoKeyPending
// signal fires first with enough detail (keyId/fingerprint/userId) for the
// UI to ask the user whether to trust it via TrustRepoKey — see
// distro.UntrustedKeyError.
func (s *SoftwareService) AddRepo(sender dbus.Sender, name, url string) (uint32, *dbus.Error) {
	s.activity.Touch()
	if err := requireFirstUpdateIdle(); err != nil {
		return 0, err
	}
	if err := requirePolkit(sender, "org.lyraos.vega.software.manage-repos"); err != nil {
		return 0, err
	}
	return s.startTransactionWithID("Adicionar repositório: "+name, func(txID uint32, report progressFunc) error {
		err := s.provider.Package().AddRepo(name, url, report)
		s.signalPendingKey(txID, err)
		return err
	})
}

// signalPendingKey fires RepoKeyPending when err says the repository is
// signed by a key the backend does not trust yet, so the UI can show the
// fingerprint and ask the user before calling TrustRepoKey.
func (s *SoftwareService) signalPendingKey(txID uint32, err error) {
	var keyErr *distro.UntrustedKeyError
	if errors.As(err, &keyErr) {
		if emitErr := s.emitRepoKeyPending(txID, keyErr.Repo, keyErr.KeyId, keyErr.Fingerprint, keyErr.UserId); emitErr != nil {
			log.Printf("vegad: emit RepoKeyPending: %v", emitErr)
		}
	}
}

// TrustRepoKey imports/trusts keyId (as previously reported via a
// RepoKeyPending signal for repo) and retries refreshing the repository.
// Without a matching pending approval (a repository registered by a package,
// such as vscode-repo or cursor-repo, or a daemon restart) the backend
// proposes the repository's key again; that also fires RepoKeyPending, so
// the UI can show the fingerprint and call TrustRepoKey once more. An empty
// keyId asks only for that check, for a repository with no expected key.
func (s *SoftwareService) TrustRepoKey(sender dbus.Sender, repo, keyId string) (uint32, *dbus.Error) {
	s.activity.Touch()
	if err := requireFirstUpdateIdle(); err != nil {
		return 0, err
	}
	if err := requirePolkit(sender, "org.lyraos.vega.software.manage-repos"); err != nil {
		return 0, err
	}
	return s.startTransactionWithID("Confiar em chave de repositório: "+repo, func(txID uint32, report progressFunc) error {
		err := s.provider.Package().TrustRepoKey(repo, keyId, report)
		s.signalPendingKey(txID, err)
		return err
	})
}

// RefreshRepos refreshes the metadata of every enabled repository now
// (zypper refresh), whatever the age of the last update check, so a user
// who just fixed the network or a repository does not wait for the next
// check. The update status is then recomputed in the background.
func (s *SoftwareService) RefreshRepos(sender dbus.Sender) (uint32, *dbus.Error) {
	s.activity.Touch()
	if err := requireFirstUpdateIdle(); err != nil {
		return 0, err
	}
	if err := requirePolkit(sender, "org.lyraos.vega.software.manage-repos"); err != nil {
		return 0, err
	}
	return s.startTransaction("Atualizar repositórios", func(report progressFunc, _ packageProgressFunc) error {
		report(0, "Atualizando repositórios...")
		if err := s.provider.Package().SyncDatabase(); err != nil {
			return refreshReposError(err)
		}
		report(100, "Repositórios atualizados")
		s.startUpdateRecheck()
		return nil
	})
}

// refreshReposError explains a RefreshRepos failure. zypper refreshes the
// other repositories when one fails, so the message says which kind of
// repository was left behind. A key still to be approved is approved where
// the repository was added; the refresh never trusts it.
func refreshReposError(err error) error {
	var key *distro.UntrustedKeyError
	if errors.As(err, &key) {
		log.Printf("vegad: atualizar repositórios: %v", err)
		return errors.New("Um dos repositórios usa uma chave de assinatura que ainda não foi aprovada e não pôde ser atualizado; os demais foram atualizados. Aprove a chave ao instalar o aplicativo desse repositório.")
	}
	return err
}

// startUpdateRecheck recomputes the update status in the background unless
// a check is already running.
func (s *SoftwareService) startUpdateRecheck() {
	s.updateCheckMu.Lock()
	start := !s.updateChecking
	s.updateChecking = true
	s.updateCheckMu.Unlock()
	if start {
		go s.refreshUpdateStatus()
	}
}
