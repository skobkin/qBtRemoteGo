package ui

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/storage"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"fyne.io/systray"

	fyneupdate "github.com/skobkin/go4updates/ui/fyne/update"

	appcore "github.com/skobkin/qbtremotego/internal/app"
	"github.com/skobkin/qbtremotego/internal/config"
	"github.com/skobkin/qbtremotego/internal/credentials"
	"github.com/skobkin/qbtremotego/internal/logging"
	"github.com/skobkin/qbtremotego/internal/notify"
	"github.com/skobkin/qbtremotego/internal/platform"
	"github.com/skobkin/qbtremotego/internal/qbt"
	"github.com/skobkin/qbtremotego/internal/resources"
	"github.com/skobkin/qbtremotego/internal/secretscrub"
)

type application struct {
	fyApp  fyne.App
	window fyne.Window
	logger *slog.Logger

	controller *appcore.Controller
	logManager *logging.Manager

	allTorrents      []qbt.Torrent
	visibleTorrents  []qbt.Torrent
	selection        map[string]bool
	selectionAnchor  string
	filterQuery      string
	transfer         qbt.TransferInfo
	serverState      qbt.ServerState
	serverStateKnown bool
	connectionState  connectionState
	// serverVersion is written by the UI thread (refresh, settings save) and
	// read by the poll goroutine when deciding whether to probe the version;
	// it holds a string.
	serverVersion  atomic.Value
	lastError      string
	credentialWait string
	// windowVisible is written by UI callbacks and read by the poll goroutine
	// to pick the refresh interval.
	windowVisible  atomic.Bool
	trayAvailable  bool
	settingsWindow fyne.Window
	// savingSettings is set from pressing Save until all of it is stored.
	savingSettings    bool
	serverSettings    *serverSettingsWindow
	searchWindow      *searchWindow
	pendingInvocation appcore.InvocationBatch

	// updateChecker is nil when the update manager failed to construct; every
	// update entry point tolerates that. checkingUpdates guards against
	// concurrent manual checks.
	updateChecker   updateChecker
	checkingUpdates atomic.Bool

	// executable is the running binary's path, resolved at startup because an
	// update moves it aside; empty when unknown.
	executable string
	// selfUpdate configures the update dialog's Update action.
	selfUpdate fyneupdate.SelfUpdate
	// installGuard is nil when this build or setup offers no self-update.
	installGuard      *installGuard
	cleanupSelfUpdate func(context.Context) error
	// selfUpdateReady is closed once the startup cleanup is over.
	selfUpdateReady chan struct{}
	// restartRequested makes Run ask its caller to start the new version.
	restartRequested atomic.Bool

	list           *widget.List
	listRows       []*torrentListRow
	tableHeader    *torrentHeaderRow
	tablePreview   *canvas.Rectangle
	tableScroll    *container.Scroll
	statusBar      *statusBar
	connectionIcon *hoverIcon
	slowModeIcon   *hoverIcon
	// emptyState replaces an empty torrent list with a message and an action.
	emptyState        *fyne.Container
	emptyStateMessage *widget.Label
	emptyStateAction  *widget.Button
	// Toolbar actions that need a selection; see syncSelectionActions.
	removeButton *buttonWithTooltip
	startButton  *buttonWithTooltip
	stopButton   *buttonWithTooltip
	// searchButton is shown only while a search provider is configured.
	searchButton      *buttonWithTooltip
	filterEntry       *searchEntry
	filterClear       *widget.Button
	filterFieldButton *widget.Button
	// filterField is what the search matches: "name" or "location".
	filterField    string
	tooltipLayer   *tooltipOverlay
	tooltipManager *hoverTooltipManager
	columnWidths   map[string]float32
	compactRows    bool
	previewX       float32
	// tableWidth is the torrent table's laid-out width; the flexible Name
	// column absorbs whatever the other columns leave of it.
	tableWidth float32
	// visibleColumns holds the enabled column keys; nil means the defaults.
	visibleColumns map[string]bool
	// notifier posts desktop notifications; completions decides when a
	// torrent has just finished downloading.
	notifier    notify.Notifier
	completions completionTracker
	// stateSelect is the toolbar quick state filter; stateFilter is the bucket
	// it selects (its option labels change with every poll's counts).
	stateSelect          *widget.Select
	stateFilter          appcore.StateFilter
	updatingStateOptions bool
	detailsHost          *torrentDetailsHost
	detailsState         *torrentDetailsState

	trayState trayState

	rowTaps rowTapSequencer

	filterTimer        *time.Timer
	contentFilterTimer *time.Timer

	// background counts the goroutines doing I/O for a UI action, so that tests
	// can wait for them.
	background sync.WaitGroup
	// Refreshes overlap: refreshStarted numbers them, and refreshApplied, which
	// belongs to the UI thread, is the newest one shown.
	refreshStarted atomic.Uint64
	refreshApplied uint64
	// Requested refreshes run one at a time; refreshQueued is set while one of
	// them is waiting for its turn.
	refreshTurn   sync.Mutex
	refreshQueued atomic.Bool
}

type trayState struct {
	desktopApp desktop.App
	showItem   *fyne.MenuItem
	speedItem  *fyne.MenuItem
	// slowModeItem toggles the alternative speed limits; its check mark
	// mirrors the server state (see syncTraySlowMode).
	slowModeItem       *fyne.MenuItem
	serverSettingsItem *fyne.MenuItem
	updateItem         *fyne.MenuItem
	quitItem           *fyne.MenuItem
}

// Run shows the application until it quits. executable is the running binary's
// path, or empty when unknown. restart reports that an installed update asks for
// that binary to be started again, which the caller must do after releasing the
// single-instance lock.
func Run(
	executable string,
	initialInvocation appcore.InvocationBatch,
	activations <-chan appcore.InvocationBatch,
) (restart bool, err error) {
	paths, err := appcore.ResolvePaths()
	if err != nil {
		return false, err
	}

	cfg, err := config.Load(paths.ConfigFile)
	if err != nil {
		return false, err
	}

	logManager, err := logging.New(cfg.Logging)
	if err != nil {
		return false, err
	}
	// One registry for the controller, which learns the credentials, and the
	// logger, which must not write them.
	secrets := secretscrub.NewRegistry()
	logManager.SetSecrets(secrets)
	// Open the log file (if enabled) so the bootstrap message below
	// also lands on disk. If the file cannot be opened, fall back to
	// stdout-only rather than aborting startup.
	if cfgErr := logManager.Configure(cfg.Logging, paths.LogFile); cfgErr != nil {
		slog.Warn("open log file at startup; continuing with stdout only", "error", cfgErr, "path", paths.LogFile)
		fallback, lerr := logging.New(cfg.Logging)
		if lerr != nil {
			return false, fmt.Errorf("configure logger: %w (fallback: %w)", cfgErr, lerr)
		}
		// The fallback became the default logger.
		fallback.SetSecrets(secrets)
	}

	logManager.Logger("bootstrap").Info(
		"starting qbtremotego",
		"version", appcore.BuildVersion(),
		"build_date", appcore.BuildDateYMD(),
	)

	controller, err := appcore.NewController(paths.ConfigFile, logManager.Logger("controller"),
		appcore.WithSecrets(secrets))
	if err != nil {
		return false, err
	}

	fyApp := app.NewWithID(appcore.ID)
	DeclareFyneDoMigration(fyApp)
	fyApp.SetIcon(resources.AppIcon())

	window := fyApp.NewWindow(mainWindowTitle(connectionStateUnknown, ""))
	window.Resize(mainWindowSize(controller.Config().UI))
	window.SetIcon(resources.AppIcon())

	ui := &application{
		fyApp:        fyApp,
		window:       window,
		logger:       logManager.Logger("ui"),
		controller:   controller,
		logManager:   logManager,
		selection:    map[string]bool{},
		detailsState: newTorrentDetailsState(),
		rowTaps:      rowTapSequencer{interval: torrentDoubleTapInterval},
		executable:   executable,

		selfUpdateReady: make(chan struct{}),
	}
	ui.windowVisible.Store(true)
	ui.notifier = newNotifier(ui.logger)

	ui.setupUpdateChecker()
	ui.setupSelfUpdate()

	ui.buildMainWindow()
	ui.configureTray()
	ui.bindCloseBehavior()

	startupSyncWarnings := platform.JoinErrors(controller.SyncIntegrations())
	setupNeeded := needsConnectionSetup(controller.Config())

	startHidden := !setupNeeded && controller.Config().UI.StartMinimizedToTray && ui.trayAvailable && initialInvocation.Empty() && startupSyncWarnings == ""
	if startHidden {
		ui.windowVisible.Store(false)
	} else {
		window.Show()
	}

	if startupSyncWarnings != "" {
		dialog.ShowError(fmt.Errorf("integration warnings:\n%s", startupSyncWarnings), window)
	}

	if setupNeeded {
		fyne.Do(func() {
			ui.deferInvocationUntilConnectionSetup(initialInvocation)
			ui.openSettingsWindow()
		})
	} else if !initialInvocation.Empty() {
		fyne.Do(func() {
			ui.handleInvocation(initialInvocation)
		})
	}

	go func() {
		for batch := range activations {
			if batch.Empty() {
				continue
			}
			batch := batch
			fyne.Do(func() {
				ui.handleOrDeferInvocation(batch)
			})
		}
	}()

	// A running event loop is the sign of a healthy start that retiring the
	// previous version waits for; update checks begin after that.
	startupCtx, cancelStartup := context.WithCancel(context.Background())
	defer cancelStartup()
	fyApp.Lifecycle().SetOnStarted(func() {
		go ui.finishStartup(startupCtx, cleanupRetryDelay)
	})
	go ui.pollLoop()
	fyApp.Run()
	cancelStartup()
	// Not every way to quit passes the quit guard (termination signals do not),
	// so an update in progress is also waited for here.
	if ui.installGuard != nil {
		ui.installGuard.shutdown()
	}
	// The canvas keeps its last size after the window is gone, so the size
	// is remembered on every exit path (window close, tray quit).
	ui.persistWindowSize()
	if ui.updateChecker != nil {
		ui.updateChecker.Stop()
	}
	_ = logManager.Close()

	return ui.restartRequested.Load(), nil
}

func (a *application) buildMainWindow() {
	a.tooltipLayer = newTooltipOverlay()
	a.tooltipManager = newHoverTooltipManager(a.tooltipLayer)

	addButton := newButtonWithTooltip(a.tooltipManager, theme.ContentAddIcon(), "Add torrent", func() {
		a.openAddWindow(nil)
	})
	a.removeButton = newButtonWithTooltip(a.tooltipManager, theme.DeleteIcon(), "Remove selected torrents", func() {
		a.confirmDelete()
	})
	a.startButton = newButtonWithTooltip(a.tooltipManager, theme.MediaPlayIcon(), "Start selected torrents", func() {
		a.startSelectedTorrents()
	})
	a.stopButton = newButtonWithTooltip(a.tooltipManager, theme.MediaStopIcon(), "Stop selected torrents", func() {
		a.stopSelectedTorrents()
	})
	settingsButton := newButtonWithTooltip(a.tooltipManager, theme.SettingsIcon(), "Settings", func() {
		a.openSettingsWindow()
	})
	serverSettingsButton := newButtonWithTooltip(a.tooltipManager, theme.StorageIcon(), "Server settings (qBittorrent preferences)", func() {
		a.openServerSettingsWindow()
	})

	a.searchButton = newButtonWithTooltip(a.tooltipManager, theme.SearchIcon(), "Search torrents", func() {
		a.openSearchWindow()
	})
	a.syncSearchAvailability()

	a.stateSelect = a.buildStateFilterSelect()
	searchBox := a.buildSearchBox()
	leftTools := container.NewHBox(
		addButton,
		a.searchButton,
		newToolbarSeparator(),
		a.startButton,
		a.stopButton,
		newToolbarSeparator(),
		a.removeButton,
	)
	rightTools := container.NewHBox(
		a.stateSelect,
		searchBox,
		newToolbarSeparator(),
		serverSettingsButton,
		settingsButton,
	)

	a.statusBar = newStatusBar(a.tooltipManager)
	a.connectionIcon = newHoverIcon(a.tooltipManager, resources.ConnectionStatusIcon(""), "Connection status unavailable")
	a.slowModeIcon = newHoverIcon(a.tooltipManager, resources.SlowModeIcon(false), "Slow mode: off")
	a.slowModeIcon.SetOnTapped(a.toggleSlowMode)

	toolbar := container.NewBorder(nil, nil, leftTools, rightTools)

	center := container.NewStack(a.buildTorrentTable(), a.buildEmptyState())
	a.detailsHost = newTorrentDetailsHost(a, center)
	statusIcons := container.NewHBox(a.slowModeIcon, a.connectionIcon)
	// The override trims the labels' inner padding so the row hugs the text.
	statusBar := container.NewBorder(nil, nil, nil, statusIcons,
		container.NewThemeOverride(a.statusBar.root, newCompactStatusTheme()))
	bottom := container.NewBorder(widget.NewSeparator(), nil, nil, nil, statusBar)
	content := container.NewBorder(toolbar, bottom, nil, nil, a.detailsHost.Root())
	a.window.SetContent(container.NewStack(content, a.tooltipLayer))
	a.installMainShortcuts()
	a.installFileDrop()

	a.refreshVisibleTorrents()
}

func (a *application) bindCloseBehavior() {
	if !a.trayAvailable {
		a.window.SetCloseIntercept(a.closeMainWindow)
		return
	}
	a.window.SetCloseIntercept(a.hideMainWindow)
}

// showMainWindow reveals the main window and records visibility for the poll
// interval.
func (a *application) showMainWindow() {
	a.windowVisible.Store(true)
	a.window.Show()
	a.window.RequestFocus()
}

// hideMainWindow tucks the main window into the tray and records visibility
// for the poll interval.
func (a *application) hideMainWindow() {
	a.persistWindowSize()
	a.windowVisible.Store(false)
	a.window.Hide()
}

// toggleMainWindow hides the main window when shown and shows it when hidden:
// the standard left-click behaviour for a tray-controlled window.
func (a *application) toggleMainWindow() {
	if a.windowVisible.Load() {
		a.hideMainWindow()
		return
	}
	a.showMainWindow()
}

func (a *application) configureTray() {
	desk, ok := a.fyApp.(desktop.App)
	if !ok {
		return
	}

	// Left-click on the tray icon toggles the main window (show if hidden,
	// hide if shown).
	//
	// This must be registered before the tray item is published. fyne.io/systray
	// snapshots ItemIsMenu from the tapped callbacks while exporting its DBus
	// properties in nativeStart and never updates the snapshot; ItemIsMenu=true
	// makes the desktop open the context menu on left-click instead of calling
	// Activate. Fyne defers nativeStart to fyne.App.Run, so registering here —
	// before SetSystemTrayMenu publishes the menu — keeps the property
	// deterministically false.
	systray.SetOnTapped(func() {
		fyne.Do(a.toggleMainWindow)
	})

	a.trayAvailable = true
	a.trayState = trayState{
		desktopApp: desk,
		speedItem:  fyne.NewMenuItem("Down 0 B/s | Up 0 B/s", nil),
		showItem: fyne.NewMenuItem("Open main window", func() {
			fyne.Do(a.showMainWindow)
		}),
		slowModeItem: fyne.NewMenuItem("Slow mode", func() {
			fyne.Do(a.toggleSlowMode)
		}),
		serverSettingsItem: fyne.NewMenuItem("Server settings…", func() {
			fyne.Do(a.openServerSettingsWindow)
		}),
		updateItem: fyne.NewMenuItem("Check for updates…", func() {
			fyne.Do(a.checkForUpdates)
		}),
		quitItem: a.newTrayQuitItem(),
	}
	a.trayState.speedItem.Disabled = true
	desk.SetSystemTrayIcon(resources.TrayIcon())
	desk.SetSystemTrayMenu(a.trayMenu())
	systray.SetTooltip("Down 0 B/s | Up 0 B/s")
}

// trayMenu assembles the system tray menu. It is the single source of the
// item list: updateTray republishes the menu on every poll and must stay in
// sync with configureTray.
func (a *application) trayMenu() *fyne.Menu {
	return fyne.NewMenu(appcore.Name,
		a.trayState.speedItem,
		a.trayState.showItem,
		a.trayState.slowModeItem,
		a.trayState.serverSettingsItem,
		a.trayState.updateItem,
		a.trayState.quitItem)
}

func (a *application) openSettingsWindow() {
	if a.settingsWindow != nil {
		a.settingsWindow.Show()
		a.settingsWindow.RequestFocus()
		return
	}

	cfg := a.controller.Config()

	win := a.fyApp.NewWindow("Settings")
	a.settingsWindow = win
	win.Resize(fyne.NewSize(620, 560))
	win.SetOnClosed(func() {
		if a.settingsWindow == win {
			a.settingsWindow = nil
		}
	})

	urlEntry := widget.NewEntry()
	urlEntry.SetText(cfg.Connection.URL)
	authMethod := widget.NewSelect(authMethodLabels(), nil)
	session := a.controller.SessionCredentials()
	credStatus := a.controller.CredentialStatus()
	retryActive := a.controller.CredentialRetryActive()
	// While the background retry is still loading stored keychain credentials,
	// the empty API-key field must not read as "nothing stored".
	apiKeyPending := keychainLoadPending(cfg.Connection, credStatus, session, retryActive)
	// An unresolved stored load also means the empty credential fields do not
	// mean "cleared credentials": saves and connection tests keep the stored
	// values instead of blanking them.
	credentialsUnresolved := keychainLoadUnresolved(cfg.Connection, credStatus, session)
	usernameEntry := widget.NewEntry()
	usernameEntry.SetText(session.Username)
	passwordEntry := widget.NewPasswordEntry()
	passwordEntry.SetText(session.Password)
	apiKeyEntry := widget.NewPasswordEntry()
	if apiKeyPending {
		apiKeyEntry.SetPlaceHolder("Stored in the system keychain; loading…")
	} else {
		apiKeyEntry.SetPlaceHolder("qbt_…")
	}
	apiKeyEntry.SetText(session.APIKey)
	skipTLS := widget.NewCheck("", nil)
	skipTLS.SetChecked(cfg.Connection.SkipCertificateCheck)
	hostOverrideEntry := widget.NewEntry()
	hostOverrideEntry.SetPlaceHolder("internal.example, 192.168.0.5, [::1] — :port optional")
	hostOverrideEntry.SetText(cfg.Connection.HostOverride)
	testStatus, testStatusScroll := newPinnedStatus()
	credentialSummary := widget.NewLabel(connectionCredentialStorageText(cfg.Connection, credStatus, session, retryActive))
	credentialWarning := widget.NewLabel(connectionCredentialWarningText(cfg.Connection, credStatus, session, retryActive))
	credentialWarning.Wrapping = fyne.TextWrapWord

	rememberEntry := widget.NewEntry()
	rememberEntry.SetText(fmt.Sprintf("%d", cfg.UI.RememberPathCount))
	rememberEntry.Validator = numberValidator
	rememberLastSaveLocation := widget.NewCheck("", nil)
	rememberLastSaveLocation.SetChecked(cfg.UI.RememberLastSaveLocation)
	autocomplete := widget.NewCheck("", nil)
	autocomplete.SetChecked(cfg.UI.PathAutocomplete)
	activePoll := widget.NewEntry()
	activePoll.SetText(fmt.Sprintf("%d", cfg.UI.ActivePollSeconds))
	activePoll.Validator = numberValidator
	backgroundPoll := widget.NewEntry()
	backgroundPoll.SetText(fmt.Sprintf("%d", cfg.UI.BackgroundPollSeconds))
	backgroundPoll.Validator = numberValidator
	startMinimized := widget.NewCheck("", nil)
	startMinimized.SetChecked(cfg.UI.StartMinimizedToTray)
	detailsEnabled := widget.NewCheck("", nil)
	detailsEnabled.SetChecked(cfg.UI.DetailsPanelEnabled)
	detailsMode := widget.NewSelect([]string{"Right overlay", "Bottom pane"}, nil)
	// Seed from the stored mode, not the effective one: detailsModeFromConfig
	// maps a disabled panel to "off", and seeding that would silently rewrite
	// the stored overlay choice to the default pane on the next save.
	detailsMode.SetSelected(detailsModeSelectLabel(detailsPanelMode(cfg.UI.DetailsPanelMode)))
	compactRows := widget.NewCheck("", nil)
	compactRows.SetChecked(cfg.UI.CompactRows)
	notifyOnComplete := widget.NewCheck("", nil)
	notifyOnComplete.SetChecked(cfg.UI.NotifyOnComplete)
	checkUpdates := widget.NewCheck("", nil)
	checkUpdates.SetChecked(cfg.Updates.CheckAutomatically)
	logLevel := widget.NewSelect(logging.SupportedLevels(), nil)
	logLevel.SetSelected(cfg.Logging.Level)
	logToFile := widget.NewCheck("", nil)
	logToFile.SetChecked(cfg.Logging.LogToFile)

	registerMagnet := widget.NewCheck("", nil)
	registerMagnet.SetChecked(cfg.Integration.RegisterMagnetHandler)
	registerTorrent := widget.NewCheck("", nil)
	registerTorrent.SetChecked(cfg.Integration.RegisterTorrentHandler)
	startWithSystem := widget.NewCheck("", nil)
	startWithSystem.SetChecked(cfg.Integration.StartWithSystem)

	urlItem := widget.NewFormItem("URL", urlEntry)
	authMethodItem := widget.NewFormItem("Authentication", authMethod)
	usernameItem := widget.NewFormItem("Username", usernameEntry)
	passwordItem := widget.NewFormItem("Password", passwordEntry)
	apiKeyItem := widget.NewFormItem("API key", apiKeyEntry)
	skipTLSItem := widget.NewFormItem("Skip certificate validation", skipTLS)
	storageItem := widget.NewFormItem("Credential storage", credentialSummary)

	authFormItems := func(method config.AuthMethod) []*widget.FormItem {
		if method == config.AuthMethodAPIKey {
			return []*widget.FormItem{urlItem, authMethodItem, apiKeyItem, skipTLSItem, storageItem}
		}
		return []*widget.FormItem{urlItem, authMethodItem, usernameItem, passwordItem, skipTLSItem, storageItem}
	}
	connectionForm := widget.NewForm(authFormItems(cfg.Connection.AuthMethod)...)

	// The advanced section sits outside connectionForm so auth-method
	// switches, which rebuild the form items, leave the accordion and its
	// entry untouched.
	hostOverrideHint := widget.NewLabel("Connect via this host or IP instead of the URL host (VPN/LAN). The URL host still applies to the HTTP Host header and TLS certificate. Add \":port\" to override the port.")
	hostOverrideHint.Wrapping = fyne.TextWrapWord
	connectionAdvanced, _ := newAdvancedAccordion(container.NewVBox(
		hostOverrideHint,
		widget.NewForm(widget.NewFormItem("Host override", hostOverrideEntry)),
	), false)

	torrentListContent := torrentListSettingsContent(torrentListSettingsControls{
		compactRows:    compactRows,
		detailsEnabled: detailsEnabled,
		detailsMode:    detailsMode,
		activePoll:     activePoll,
		backgroundPoll: backgroundPoll,
	})
	addingContent := addingSettingsContent(addingSettingsControls{
		rememberCount:    rememberEntry,
		rememberLastPath: rememberLastSaveLocation,
		pathAutocomplete: autocomplete,
	})
	applicationContent := applicationSettingsContent(applicationSettingsControls{
		startMinimized: startMinimized,
		checkUpdates:   checkUpdates,
		logLevel:       logLevel,
		logToFile:      logToFile,
	})

	magneticoForm := newMagneticoSettingsForm(cfg.Search.Magnetico, a.controller.SearchToken(), a.controller.SearchTokenStored())
	magneticoForm.setTester(a.controller.TestSearchProvider)

	integrationContent := integrationSettingsContent(integrationSettingsControls{
		registerMagnet:   registerMagnet,
		registerTorrent:  registerTorrent,
		startWithSystem:  startWithSystem,
		notifyOnComplete: notifyOnComplete,
		search:           []fyne.CanvasObject{magneticoForm.root},
	})

	testButton := widget.NewButton("Test connection", func() {
		testStatus.SetText("Testing connection...")
		testedCreds := credentials.Credentials{
			Username: usernameEntry.Text,
			Password: passwordEntry.Text,
			APIKey:   strings.TrimSpace(apiKeyEntry.Text),
		}
		if credentialsUnresolved {
			testedCreds = mergeUnloadedCredentials(testedCreds, a.controller.SessionCredentials())
		}
		go func() {
			err := a.controller.TestConnection(context.Background(), config.ConnectionConfig{
				URL:                  urlEntry.Text,
				AuthMethod:           authMethodKey(authMethod.Selected),
				SkipCertificateCheck: skipTLS.Checked,
				HostOverride:         strings.TrimSpace(hostOverrideEntry.Text),
			}, testedCreds)
			fyne.Do(func() {
				if err != nil {
					// The status label truncates long errors, so log the
					// full message with context for diagnosis.
					a.logger.Warn("connection test failed",
						"remote", strings.TrimSpace(urlEntry.Text),
						"error", err)
					testStatus.SetText("Connection test failed: " + err.Error())
					return
				}
				testStatus.SetText("Connection successful.")
			})
		}()
	})

	connectionTabContent := container.NewVBox(connectionForm, connectionAdvanced, credentialWarning, testButton, testStatusScroll)
	updateAuthFields := func() {
		method := authMethodKey(authMethod.Selected)
		connectionForm.Items = authFormItems(method)
		connectionForm.Refresh()
		credentialWarning.SetText(connectionCredentialWarningText(
			config.ConnectionConfig{
				AuthMethod:             method,
				CredentialStorage:      cfg.Connection.CredentialStorage,
				KeychainHasCredentials: cfg.Connection.KeychainHasCredentials,
			},
			a.controller.CredentialStatus(),
			a.controller.SessionCredentials(),
			a.controller.CredentialRetryActive(),
		))
	}
	// Wire the select only after the tab content exists: SetSelected fires
	// OnChanged immediately, rebuilding the form for the initial method.
	authMethod.OnChanged = func(string) { updateAuthFields() }
	authMethod.SetSelected(authMethodLabel(cfg.Connection.AuthMethod))

	finishSave := func(updated config.AppConfig) {
		if cfg.Logging.Level != updated.Logging.Level || cfg.Logging.LogToFile != updated.Logging.LogToFile {
			paths, pathsErr := appcore.ResolvePaths()
			if pathsErr != nil {
				dialog.ShowError(fmt.Errorf("resolve app paths: %w", pathsErr), win)
				return
			}
			if err := a.logManager.Configure(updated.Logging, paths.LogFile); err != nil {
				dialog.ShowError(fmt.Errorf("apply log settings: %w", err), win)
				return
			}
			a.logger = a.logManager.Logger("ui")
			if a.searchWindow != nil {
				a.searchWindow.logger = a.logger
			}
			a.controller.SetLogger(a.logManager.Logger("controller"))
			if a.updateChecker != nil {
				// The checker captured the startup logger; Configure has
				// closed the file behind it, so point it at the fresh one.
				a.updateChecker.SetLogger(a.logManager.Logger("updates"))
			}
			a.logger.Info(
				"updated log settings from settings",
				"level", updated.Logging.Level,
				"log_to_file", updated.Logging.LogToFile,
			)
		}
		if cfg.Updates.CheckAutomatically != updated.Updates.CheckAutomatically {
			a.applyUpdateCheckSetting(updated.Updates.CheckAutomatically)
		}
		// The connection settings may have changed (e.g. a different server URL),
		// so the cached server version no longer applies; the next connected
		// refresh probes it again.
		a.serverVersion.Store("")
		a.window.SetTitle(mainWindowTitle(a.connectionState, ""))
		a.compactRows = updated.UI.CompactRows
		a.refreshDetailsPresentation()
		a.ensureDetailsFocusForSelection()
		a.refreshVisibleTorrents()
		win.Close()
		a.handlePendingInvocationAfterConnectionSetup()
	}

	// The keychain can take as long as the user needs to unlock the wallet, so
	// saving runs in the background while this shows. It covers the form: the
	// window closes after the save, and edits made meanwhile would be lost.
	activity := widget.NewActivity()
	savingPopup := widget.NewModalPopUp(container.NewHBox(activity, widget.NewLabel("Saving…")), win.Canvas())
	savingPopup.Hide()
	showSaving := func(saving bool) {
		if saving {
			savingPopup.Show()
			activity.Start()
			return
		}
		activity.Stop()
		savingPopup.Hide()
	}

	var saveButton *widget.Button
	saveButton = widget.NewButton("Save", func() {
		rememberCount, err := parsePositiveInt(rememberEntry.Text)
		if err != nil {
			dialog.ShowError(fmt.Errorf("number of remembered paths: %w", err), win)
			return
		}
		activeSeconds, err := parsePositiveInt(activePoll.Text)
		if err != nil {
			dialog.ShowError(fmt.Errorf("active update time: %w", err), win)
			return
		}
		backgroundSeconds, err := parsePositiveInt(backgroundPoll.Text)
		if err != nil {
			dialog.ShowError(fmt.Errorf("background update time: %w", err), win)
			return
		}

		updated := a.controller.Config()
		updated.Connection.URL = urlEntry.Text
		updated.Connection.AuthMethod = authMethodKey(authMethod.Selected)
		updated.Connection.SkipCertificateCheck = skipTLS.Checked
		updated.Connection.HostOverride = strings.TrimSpace(hostOverrideEntry.Text)
		updated.UI.RememberPathCount = rememberCount
		updated.UI.RememberLastSaveLocation = rememberLastSaveLocation.Checked
		updated.UI.PathAutocomplete = autocomplete.Checked
		updated.UI.ActivePollSeconds = activeSeconds
		updated.UI.BackgroundPollSeconds = backgroundSeconds
		updated.UI.StartMinimizedToTray = startMinimized.Checked
		updated.UI.DetailsPanelEnabled = detailsEnabled.Checked
		// The enable checkbox is the sole on/off control; the select always
		// stores a concrete mode so it survives disabled periods.
		updated.UI.DetailsPanelMode = string(detailsModeFromLabel(detailsMode.Selected))
		updated.UI.CompactRows = compactRows.Checked
		updated.UI.NotifyOnComplete = notifyOnComplete.Checked
		updated.Updates.CheckAutomatically = checkUpdates.Checked
		updated.Logging.Level = logLevel.Selected
		updated.Logging.LogToFile = logToFile.Checked
		updated.Integration.RegisterMagnetHandler = registerMagnet.Checked
		updated.Integration.RegisterTorrentHandler = registerTorrent.Checked
		updated.Integration.StartWithSystem = startWithSystem.Checked

		editedCreds := credentials.Credentials{
			Username: usernameEntry.Text,
			Password: passwordEntry.Text,
			APIKey:   strings.TrimSpace(apiKeyEntry.Text),
		}
		// Fields left empty while the stored keychain load is unresolved keep
		// the stored values: the form could not show them, and saving blanks
		// would destroy the payload.
		if credentialsUnresolved {
			editedCreds = mergeUnloadedCredentials(editedCreds, a.controller.SessionCredentials())
		}
		if apiKeyRequired(updated.Connection.AuthMethod, cfg.Connection.AuthMethod, editedCreds.APIKey, credentialsUnresolved) {
			dialog.ShowError(errors.New("API key is required when API key authentication is selected"), win)
			return
		}
		// Only the active method's key is validated: canonicalCredentials drops
		// credentials of inactive methods on save, so a stored key that failed
		// to load cleanly — still sitting in the hidden entry — must not block
		// saving a password-mode configuration.
		if updated.Connection.AuthMethod == config.AuthMethodAPIKey && editedCreds.APIKey != "" {
			if err := qbt.ValidateAPIKey(editedCreds.APIKey); err != nil {
				dialog.ShowError(err, win)
				return
			}
		}

		if err := magneticoForm.validate(); err != nil {
			dialog.ShowError(err, win)
			return
		}
		searchSettings := config.SearchConfig{Magnetico: magneticoForm.config()}
		searchToken := magneticoForm.tokenInput()

		// The window stays open until the save is over: it has nowhere else to
		// report errors, and the settings are saved in two steps.
		saveButton.Disable()
		a.savingSettings = true
		win.SetCloseIntercept(func() {})
		showSaving(true)
		endSave := func() {
			showSaving(false)
			a.savingSettings = false
			saveButton.Enable()
			win.SetCloseIntercept(nil)
		}

		var saveWithFallback func(appcore.CredentialFallbackChoice)
		saveWithFallback = func(fallback appcore.CredentialFallbackChoice) {
			showSaving(true)
			a.background.Go(func() {
				result, err := a.controller.SaveSettings(context.Background(), updated, editedCreds, fallback)
				fyne.Do(func() {
					if result.DecisionRequired {
						showSaving(false)
						message := "System keychain is unavailable.\n\nPress OK to save the connection credentials or API key in plain text in the local config file.\nPress Cancel to keep the edited credentials only for this session."
						if result.CredentialStatus.Message != "" {
							message = result.CredentialStatus.Message + "\n\nPress OK to save the connection credentials or API key in plain text in the local config file.\nPress Cancel to keep the edited credentials only for this session."
						}
						dialog.ShowConfirm("Store credentials as plain text?", message, func(ok bool) {
							if ok {
								saveWithFallback(appcore.CredentialFallbackPlaintext)
								return
							}
							saveWithFallback(appcore.CredentialFallbackSessionOnly)
						}, win)

						return
					}
					endSave()
					if err != nil {
						dialog.ShowError(fmt.Errorf("settings saved with integration warnings:\n%w", err), win)
					}
					finishSave(updated)
				})
			})
		}

		// Search settings go first: if their token cannot be stored, nothing
		// else is saved either.
		a.background.Go(func() {
			err := a.controller.SaveSearchSettings(context.Background(), searchSettings, searchToken)
			fyne.Do(func() {
				if err != nil {
					endSave()
					dialog.ShowError(fmt.Errorf("save search settings: %w", err), win)
					return
				}
				magneticoForm.saved(a.controller.Config().Search.Magnetico, a.controller.SearchToken(), a.controller.SearchTokenStored())
				a.syncSearchAvailability()
				saveWithFallback(appcore.CredentialFallbackUnspecified)
			})
		})
	})

	tabs := container.NewAppTabs(
		newSettingsTab("Connection", connectionTabContent),
		newSettingsTab("Torrent list", torrentListContent),
		newSettingsTab("Adding", addingContent),
		newSettingsTab("Integration", integrationContent),
		newSettingsTab("Application", applicationContent),
	)
	tabs.SetTabLocation(container.TabLocationTop)

	content := container.NewBorder(
		nil,
		container.NewPadded(container.NewHBox(layout.NewSpacer(), saveButton)),
		nil,
		nil,
		tabs,
	)

	win.SetContent(content)
	win.Show()
}

func needsConnectionSetup(cfg config.AppConfig) bool {
	return strings.TrimSpace(cfg.Connection.URL) == ""
}

// connectionState tracks what the last completed refresh revealed about the
// qBittorrent connection; it drives the main window title.
type connectionState int

const (
	// connectionStateUnknown means no refresh has completed yet.
	connectionStateUnknown connectionState = iota
	connectionStateConnected
	connectionStateDisconnected
)

func mainWindowTitle(state connectionState, serverVersion string) string {
	title := appcore.Name + " " + appcore.BuildVersion()
	switch state {
	case connectionStateDisconnected:
		return title + " x disconnected"
	case connectionStateConnected:
		if version := strings.TrimSpace(serverVersion); version != "" {
			return title + " -> qBittorrent " + version
		}
	}

	return title
}

func mergeInvocationBatches(dst, src appcore.InvocationBatch) appcore.InvocationBatch {
	dst.MagnetLinks = append(dst.MagnetLinks, src.MagnetLinks...)
	dst.TorrentFiles = append(dst.TorrentFiles, src.TorrentFiles...)

	return dst
}

func (a *application) handleOrDeferInvocation(batch appcore.InvocationBatch) {
	if needsConnectionSetup(a.controller.Config()) {
		a.deferInvocationUntilConnectionSetup(batch)
		a.windowVisible.Store(true)
		a.window.Show()
		a.window.RequestFocus()
		a.openSettingsWindow()
		return
	}

	a.handleInvocation(batch)
}

func (a *application) deferInvocationUntilConnectionSetup(batch appcore.InvocationBatch) {
	if batch.Empty() {
		return
	}
	a.pendingInvocation = mergeInvocationBatches(a.pendingInvocation, batch)
}

func (a *application) handlePendingInvocationAfterConnectionSetup() {
	if needsConnectionSetup(a.controller.Config()) || a.pendingInvocation.Empty() {
		return
	}

	pending := a.pendingInvocation
	a.pendingInvocation = appcore.InvocationBatch{}
	a.handleInvocation(pending)
}

const (
	authMethodLabelPassword = "Username & password (deprecated)"
	authMethodLabelAPIKey   = "API key"
)

func authMethodLabels() []string {
	return []string{authMethodLabelAPIKey, authMethodLabelPassword}
}

func authMethodLabel(method config.AuthMethod) string {
	if method == config.AuthMethodAPIKey {
		return authMethodLabelAPIKey
	}

	return authMethodLabelPassword
}

func authMethodKey(label string) config.AuthMethod {
	if strings.TrimSpace(label) == authMethodLabelAPIKey {
		return config.AuthMethodAPIKey
	}

	return config.AuthMethodPassword
}

// keychainLoadUnresolved reports whether the config says credentials are stored
// in the system keychain but none were loaded into the session and the keychain
// state is not "available" — the boot race, where the wallet had not finished
// unlocking. Without the stored marker a "not found" reads as available
// (nothing stored), so it does not count.
func keychainLoadUnresolved(conn config.ConnectionConfig, status credentials.Status, session credentials.Credentials) bool {
	return conn.CredentialStorage == config.CredentialStorageKeychain &&
		conn.KeychainHasCredentials &&
		session == credentials.Credentials{} &&
		status.State != credentials.StateAvailable
}

// keychainLoadPending narrows the unresolved shape to a running background
// retry. Once the retry has ended — an unreadable payload, an unsupported
// keychain, or the attempt cap — the same shape is a terminal failure and is
// presented through its status message instead of "retrying".
func keychainLoadPending(
	conn config.ConnectionConfig,
	status credentials.Status,
	session credentials.Credentials,
	retryActive bool,
) bool {
	return keychainLoadUnresolved(conn, status, session) && retryActive
}

// mergeUnloadedCredentials fills the empty fields of the edited settings-form
// credentials from credentials stored in the keychain that the form could not
// show (a pending or failed startup load). Typed values win, so replacing the
// stored credentials still works.
func mergeUnloadedCredentials(edited, stored credentials.Credentials) credentials.Credentials {
	if edited.Username == "" {
		edited.Username = stored.Username
	}
	if edited.Password == "" {
		edited.Password = stored.Password
	}
	if edited.APIKey == "" {
		edited.APIKey = stored.APIKey
	}

	return edited
}

// apiKeyRequired reports whether saving in API-key mode with an empty key
// field must be rejected. While a stored keychain load is unresolved, the
// empty field means "keep the stored key", so the save goes through and the
// controller keeps the payload — but only when saving the method the
// unresolved payload belongs to. Switching methods leaves the stored payload
// behind (canonicalCredentials drops it on save), so the new method must be
// given a real key.
func apiKeyRequired(method, storedMethod config.AuthMethod, editedKey string, loadUnresolved bool) bool {
	loadUnresolved = loadUnresolved && method == storedMethod
	return method == config.AuthMethodAPIKey && strings.TrimSpace(editedKey) == "" && !loadUnresolved
}

func connectionCredentialStorageText(
	conn config.ConnectionConfig,
	status credentials.Status,
	session credentials.Credentials,
	retryActive bool,
) string {
	switch conn.CredentialStorage {
	case config.CredentialStorageKeychain:
		if keychainLoadUnresolved(conn, status, session) {
			// A terminal failure keeps the plain summary: the warning line
			// below carries the actionable status message.
			if retryActive {
				if backend := strings.TrimSpace(status.Backend); backend != "" {
					return "System keychain (" + backend + ") — not loaded yet, retrying"
				}
				return "System keychain — not loaded yet, retrying"
			}
			if backend := strings.TrimSpace(status.Backend); backend != "" {
				return "System keychain (" + backend + ")"
			}
			return "System keychain"
		}
		if status.Backend != "" {
			return "System keychain (" + status.Backend + ")"
		}
		return "System keychain"
	case config.CredentialStoragePlaintext:
		return "Plain text config file"
	default:
		if conn.AuthMethod == config.AuthMethodAPIKey {
			if strings.TrimSpace(session.APIKey) != "" {
				return "Session only"
			}
			return "Not saved"
		}
		if strings.TrimSpace(session.Username) != "" || session.Password != "" {
			return "Session only"
		}
		return "Not saved"
	}
}

const authMethodPasswordDeprecationNotice = "Username & password authentication is deprecated; consider switching to an API key (requires qBittorrent v5.2.0 or newer)."

// keychainPendingLoadWarning is the Settings hint shown while the background
// retry is still loading stored keychain credentials.
const keychainPendingLoadWarning = "Credentials are stored in the system keychain but have not been loaded yet; qBtRemoteGo keeps retrying in the background."

func connectionCredentialWarningText(
	conn config.ConnectionConfig,
	status credentials.Status,
	session credentials.Credentials,
	retryActive bool,
) string {
	warning := connectionStorageWarningText(conn, status, session, retryActive)
	if conn.AuthMethod != config.AuthMethodPassword {
		return warning
	}

	if warning == "" {
		return authMethodPasswordDeprecationNotice
	}

	return authMethodPasswordDeprecationNotice + " " + warning
}

func connectionStorageWarningText(
	conn config.ConnectionConfig,
	status credentials.Status,
	session credentials.Credentials,
	retryActive bool,
) string {
	switch conn.CredentialStorage {
	case config.CredentialStorageKeychain:
		if keychainLoadUnresolved(conn, status, session) {
			if retryActive {
				return keychainPendingLoadWarning
			}
			// Terminal failure: no retry is running, so the stored status
			// message (unreadable payload, exhausted attempts) is the warning.
			if message := strings.TrimSpace(status.Message); message != "" {
				return message
			}
		}
		if status.State == credentials.StateAvailable {
			return ""
		}
		message := status.Message
		if strings.TrimSpace(message) == "" {
			message = "System keychain is currently unavailable."
		}
		return "Warning: Credentials are configured to use the system keychain, but it is currently unavailable. " + message
	case config.CredentialStoragePlaintext:
		if conn.AuthMethod == config.AuthMethodAPIKey {
			return "Warning: The API key is stored in plain text in the local config file."
		}
		return "Warning: Credentials are stored in plain text in the local config file."
	default:
		if conn.AuthMethod == config.AuthMethodAPIKey {
			if strings.TrimSpace(session.APIKey) != "" {
				return "The API key is stored only in memory for this run."
			}
			return ""
		}
		if strings.TrimSpace(session.Username) != "" || session.Password != "" {
			return "Credentials are stored only in memory for this run."
		}
		return ""
	}
}

func (a *application) handleInvocation(batch appcore.InvocationBatch) {
	a.logger.Info("handling activation in UI", "magnet_links", batch.MagnetLinks, "torrent_files", batch.TorrentFiles)
	a.windowVisible.Store(true)
	a.window.Show()
	a.window.RequestFocus()

	if len(batch.MagnetLinks) > 0 {
		a.openAddWindow(&appcore.AddDialogPrefill{
			SourceType:  qbt.SourceMagnet,
			MagnetLinks: batch.MagnetLinks,
		})
	}
	for _, torrentFile := range batch.TorrentFiles {
		a.openAddWindow(&appcore.AddDialogPrefill{
			SourceType:      qbt.SourceTorrentFile,
			TorrentFilePath: torrentFile,
		})
	}
}

// addWindowOptions tweak how the Add dialog opens.
type addWindowOptions struct {
	// browse opens the .torrent file picker as soon as the dialog shows.
	browse bool
}

func (a *application) openAddWindow(prefill *appcore.AddDialogPrefill) {
	a.openAddWindowWith(prefill, addWindowOptions{})
}

func (a *application) openAddWindowWith(prefill *appcore.AddDialogPrefill, opts addWindowOptions) *addTorrentDialog {
	win := a.fyApp.NewWindow("Add Torrent")

	cfg := a.controller.Config()
	data := appcore.AddDialogData{
		SourceType:     qbt.SourceMagnet,
		ManagementMode: "Manual",
		StartTorrent:   true,
		StopCondition:  "None",
		ContentLayout:  "Original",
		SavePath:       "",
	}
	if prefill != nil {
		data.SourceType = prefill.SourceType
		data.TorrentFilePath = prefill.TorrentFilePath
		data.MagnetText = strings.Join(prefill.MagnetLinks, "\n")
	} else if clipboard := a.fyApp.Clipboard(); clipboard != nil {
		// Opened by hand: offer magnet links the user just copied.
		data.MagnetText = strings.Join(clipboardMagnets(clipboard.Content()), "\n")
	}
	var shouldFetchDefaultSavePath bool
	data.SavePath, shouldFetchDefaultSavePath = initialAddDialogSavePath(cfg.UI)

	status, statusScroll := newPinnedStatus()
	setStatus := func(message string) {
		status.SetText(message)
		statusScroll.ScrollToTop()
	}

	sourceSelect := widget.NewRadioGroup([]string{addSourceTorrentFile, addSourceMagnet}, nil)
	sourceSelect.Horizontal = true
	if data.SourceType == qbt.SourceTorrentFile {
		sourceSelect.SetSelected(addSourceTorrentFile)
	} else {
		sourceSelect.SetSelected(addSourceMagnet)
	}

	// submit is assigned below; the entries' Ctrl+Enter goes through trySubmit,
	// which respects the disabled state.
	var submit *widget.Button
	trySubmit := func() {
		if submit != nil && !submit.Disabled() {
			submit.OnTapped()
		}
	}
	closeWindow := func() { win.Close() }
	fileEntry := newSubmitEntry(false, trySubmit, closeWindow)
	fileEntry.SetPlaceHolder("Path to .torrent file")
	fileEntry.SetText(data.TorrentFilePath)
	magnetEntry := newSubmitEntry(true, trySubmit, closeWindow)
	magnetEntry.SetMinRowsVisible(4)
	magnetEntry.SetPlaceHolder("One magnet link per line")
	magnetEntry.SetText(data.MagnetText)
	sourceContainer := container.NewStack()

	managementSelect := widget.NewSelect([]string{"Manual", "Auto"}, nil)
	managementSelect.SetSelected(data.ManagementMode)
	// Automatic management ignores the typed save path, so qBittorrent won't
	// create it: hold the new directory notice back in that mode.
	pathMissing := false
	setPathStatus := func(message string) {
		pathMissing = message == newDirectoryNotice
		if pathMissing && managementSelect.Selected == "Auto" {
			message = ""
		}
		setStatus(message)
	}
	managementSelect.OnChanged = func(mode string) {
		switch {
		case mode == "Auto" && status.Text == newDirectoryNotice:
			setStatus("")
		case mode == "Manual" && pathMissing && status.Text == "":
			setStatus(newDirectoryNotice)
		}
	}

	savePathEntry := newPathAutocompleteEntry(
		cfg.UI.RecentSavePaths,
		a.controller.SuggestDirectories,
		setPathStatus,
	)
	savePathEntry.checkDirectory = a.controller.CheckDirectory
	savePathEntry.SetText(data.SavePath)
	// Categories and tags are filled in once the server has answered.
	categoryEntry := widget.NewSelectEntry(nil)
	tagsEntry := newTagAutocompleteEntry(nil)
	tagsEntry.SetPlaceHolder("Comma-separated")
	stopSelect := widget.NewSelect([]string{"None", "Metadata received", "Files checked"}, nil)
	stopSelect.SetSelected(data.StopCondition)
	contentLayoutSelect := widget.NewSelect([]string{"Original", "Create subfolder", "Don't create subfolder"}, nil)
	contentLayoutSelect.SetSelected(data.ContentLayout)

	renameEntry := widget.NewEntry()
	startCheck := widget.NewCheck("", nil)
	startCheck.SetChecked(true)
	topOfQueue := widget.NewCheck("", nil)
	skipHashCheck := widget.NewCheck("", nil)
	sequential := widget.NewCheck("", nil)
	firstLastPieces := widget.NewCheck("", nil)

	downloadLimitEntry := widget.NewEntry()
	downloadLimitEntry.Validator = optionalNumberValidator
	uploadLimitEntry := widget.NewEntry()
	uploadLimitEntry.Validator = optionalNumberValidator

	browseButton := widget.NewButtonWithIcon("Browse", theme.FolderOpenIcon(), func() {
		fileDialog := dialog.NewFileOpen(func(reader fyne.URIReadCloser, err error) {
			if err != nil {
				setStatus(err.Error())
				return
			}
			if reader == nil {
				return
			}
			fileEntry.SetText(reader.URI().Path())
			_ = reader.Close()
		}, win)
		fileDialog.SetFilter(storage.NewExtensionFileFilter([]string{".torrent"}))
		fileDialog.Show()
	})

	updateSource := func(selected string) {
		if selected == addSourceTorrentFile {
			sourceContainer.Objects = []fyne.CanvasObject{
				container.NewBorder(nil, nil, nil, browseButton, fileEntry),
			}
			data.SourceType = qbt.SourceTorrentFile
		} else {
			sourceContainer.Objects = []fyne.CanvasObject{magnetEntry}
			data.SourceType = qbt.SourceMagnet
		}
		sourceContainer.Refresh()
	}

	basicItems, advancedItems := buildAddTorrentFormSections(addTorrentFormControls{
		sourceSelect:       sourceSelect,
		sourceContainer:    sourceContainer,
		savePathEntry:      savePathEntry,
		categoryEntry:      categoryEntry,
		startCheck:         startCheck,
		managementSelect:   managementSelect,
		renameEntry:        renameEntry,
		tagsEntry:          tagsEntry,
		topOfQueue:         topOfQueue,
		stopSelect:         stopSelect,
		skipHashCheck:      skipHashCheck,
		contentLayout:      contentLayoutSelect,
		sequential:         sequential,
		firstLastPieces:    firstLastPieces,
		downloadLimitEntry: downloadLimitEntry,
		uploadLimitEntry:   uploadLimitEntry,
	})
	basicForm := widget.NewForm(basicItems...)
	advancedForm := widget.NewForm(advancedItems...)
	// refitWindow is assigned once the footer exists.
	var refitWindow func()
	advancedSection := newDisclosureSection("Advanced", advancedForm, cfg.UI.AddTorrentAdvancedExpanded, func(bool) {
		if refitWindow != nil {
			refitWindow()
		}
	})
	formContent := container.NewVBox(
		basicForm,
		advancedSection.root,
	)

	var syncSubmit func()
	// dlg is assigned once all widgets exist, before the window is shown.
	var dlg *addTorrentDialog
	submit = widget.NewButton("Add", func() {
		data.TorrentFilePath = fileEntry.Text
		data.MagnetText = magnetEntry.Text
		data.ManagementMode = managementSelect.Selected
		data.SavePath = savePathEntry.Text
		data.Rename = renameEntry.Text
		data.Category = categoryEntry.Text
		data.Tags = tagsEntry.Text
		data.StartTorrent = startCheck.Checked
		data.TopOfQueue = topOfQueue.Checked
		data.StopCondition = stopSelect.Selected
		data.SkipHashCheck = skipHashCheck.Checked
		data.ContentLayout = contentLayoutSelect.Selected
		data.SequentialDownload = sequential.Checked
		data.FirstLastPieces = firstLastPieces.Checked
		data.DownloadLimitText = downloadLimitEntry.Text
		data.UploadLimitText = uploadLimitEntry.Text

		// A lookup still under way would replace the outcome of the submission.
		savePathEntry.cancelLookup()
		setStatus("Submitting torrent...")
		dlg.setSubmitting(true)
		request := data
		needsCategoryPath := dlg.needsCategoryPath()
		logger := a.logger
		a.background.Go(func() {
			if needsCategoryPath {
				request.SavePath = a.categorySavePath(logger, request.Category, request.SavePath)
			}
			outcome, err := a.controller.AddTorrent(context.Background(), request)
			fyne.Do(func() {
				a.finishAdd(dlg, request, outcome, err)
				if outcome.Added > 0 {
					a.requestRefresh()
				}
			})
		})
	})

	submit.Importance = widget.HighImportance
	cancel := widget.NewButton("Cancel", closeWindow)
	activity := widget.NewActivity()
	activity.Hide()
	buttons := container.NewHBox(activity, cancel, submit)

	// The Add button stays disabled until the active source has content, and
	// while a submission is under way.
	syncSubmit = func() {
		submitting := dlg != nil && dlg.submitting
		if !submitting && addSourceReady(sourceSelect.Selected != addSourceTorrentFile, magnetEntry.Text, fileEntry.Text) {
			submit.Enable()
		} else {
			submit.Disable()
		}
	}
	magnetEntry.OnChanged = func(string) { syncSubmit() }
	fileEntry.OnChanged = func(string) { syncSubmit() }
	sourceSelect.OnChanged = func(selected string) {
		updateSource(selected)
		syncSubmit()
	}
	updateSource(sourceSelect.Selected)
	syncSubmit()

	// Window-level keys apply when no entry has focus.
	win.Canvas().SetOnTypedKey(func(event *fyne.KeyEvent) {
		if event.Name == fyne.KeyEscape {
			closeWindow()
		}
	})
	win.Canvas().AddShortcut(&desktop.CustomShortcut{KeyName: fyne.KeyReturn, Modifier: fyne.KeyModifierShortcutDefault}, func(fyne.Shortcut) {
		trySubmit()
	})

	// The status shares the buttons' row and has a fixed size, so a message
	// never resizes the window or moves the buttons.
	bottomButtons := container.NewVBox(layout.NewSpacer(), buttons)
	footer := container.NewBorder(nil, nil, nil, bottomButtons, statusScroll)
	bodyScroll := container.NewVScroll(formContent)
	body := container.New(&cappedHeightLayout{maxHeight: addDialogMaxBodyHeight}, bodyScroll)
	content := container.NewBorder(nil, footer, nil, nil, body)
	// Expanding or collapsing Advanced changes the form height: refit the
	// window both ways and keep the scroll offset inside the form.
	refitWindow = func() {
		fitAddWindow(win)
		clampScrollOffset(bodyScroll)
	}

	// loadCtx covers what is fetched to fill in the open dialog.
	loadCtx, cancelLoad := context.WithCancel(context.Background())

	dlg = &addTorrentDialog{
		win:              win,
		sourceSelect:     sourceSelect,
		magnetEntry:      magnetEntry,
		fileEntry:        fileEntry,
		savePathEntry:    savePathEntry,
		categoryEntry:    categoryEntry,
		tagsEntry:        tagsEntry,
		managementSelect: managementSelect,
		submit:           submit,
		activity:         activity,
		cancel:           cancel,
		buttons:          buttons,
		advanced:         advancedSection,
		bodyScroll:       bodyScroll,
		form:             formContent,
		status:           status,
		setStatus:        setStatus,
		syncSubmit:       syncSubmit,
		initialSavePath:  data.SavePath,
	}
	win.SetContent(content)
	fitAddWindow(win)
	win.SetOnClosed(func() {
		dlg.closed.Store(true)
		cancelLoad()
		savePathEntry.Close()
		tagsEntry.Close()

		current := a.controller.Config()
		if current.UI.AddTorrentAdvancedExpanded == advancedSection.Open() {
			return
		}
		expanded := advancedSection.Open()
		if err := a.controller.SaveLocalUI(func(cfg *config.AppConfig) {
			cfg.UI.AddTorrentAdvancedExpanded = expanded
		}); err != nil {
			a.logger.Warn("save add torrent advanced state", "error", err)
		}
	})
	win.Show()
	if opts.browse {
		browseButton.OnTapped()
	}
	categoryEntry.OnChanged = dlg.onCategoryChanged

	logger := a.logger
	a.background.Go(func() {
		categories, tags, err := a.controller.FetchCategoriesAndTags(loadCtx)
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Info("preload categories/tags", "error", err)
		}
		// Nothing loaded leaves the dialog as it is.
		if len(categories) == 0 && len(tags) == 0 {
			return
		}
		fyne.Do(func() {
			if dlg.closed.Load() {
				return
			}
			dlg.setCategories(categories)
			setKnownTags(tagsEntry, tags)
		})
	})

	if shouldFetchDefaultSavePath {
		go func() {
			defaultSavePath, err := a.controller.FetchDefaultSavePath(loadCtx)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					a.logger.Info("load default save path", "error", err)
				}
				return
			}

			fyne.Do(func() {
				if dlg.closed.Load() || !shouldApplyLazySavePath(savePathEntry.Text, defaultSavePath) {
					return
				}
				// The server default counts as dialog-filled, so a category
				// picked later may still replace it.
				dlg.autoSavePath = strings.TrimSpace(defaultSavePath)
				savePathEntry.SetText(dlg.autoSavePath)
			})
		}()
	}

	return dlg
}

// categorySavePath asks the server for the save path of a category, and returns
// fallback if it has none. It waits for the server.
func (a *application) categorySavePath(logger *slog.Logger, name string, fallback string) string {
	categories, _, err := a.controller.FetchCategoriesAndTags(context.Background())
	if err != nil {
		logger.Info("load category save path", "category", name, "error", err)
	}
	for _, category := range categories {
		if path := strings.TrimSpace(category.SavePath); path != "" && category.Name == strings.TrimSpace(name) {
			return path
		}
	}

	return fallback
}

func initialAddDialogSavePath(cfg config.UIConfig) (string, bool) {
	if cfg.RememberLastSaveLocation && len(cfg.RecentSavePaths) > 0 {
		return cfg.RecentSavePaths[0], false
	}

	return "", true
}

func shouldApplyLazySavePath(current string, fetched string) bool {
	return strings.TrimSpace(current) == "" && strings.TrimSpace(fetched) != ""
}

type addTorrentFormControls struct {
	sourceSelect       fyne.CanvasObject
	sourceContainer    fyne.CanvasObject
	savePathEntry      fyne.CanvasObject
	categoryEntry      fyne.CanvasObject
	startCheck         fyne.CanvasObject
	managementSelect   fyne.CanvasObject
	renameEntry        fyne.CanvasObject
	tagsEntry          fyne.CanvasObject
	topOfQueue         fyne.CanvasObject
	stopSelect         fyne.CanvasObject
	skipHashCheck      fyne.CanvasObject
	contentLayout      fyne.CanvasObject
	sequential         fyne.CanvasObject
	firstLastPieces    fyne.CanvasObject
	downloadLimitEntry fyne.CanvasObject
	uploadLimitEntry   fyne.CanvasObject
}

func buildAddTorrentFormSections(controls addTorrentFormControls) (basic []*widget.FormItem, advanced []*widget.FormItem) {
	basic = []*widget.FormItem{
		widget.NewFormItem("Source type", controls.sourceSelect),
		widget.NewFormItem("Source", controls.sourceContainer),
		widget.NewFormItem("Save location", controls.savePathEntry),
		widget.NewFormItem("Category", controls.categoryEntry),
		widget.NewFormItem("Start torrent", controls.startCheck),
	}
	advanced = []*widget.FormItem{
		widget.NewFormItem("Torrent management mode", controls.managementSelect),
		widget.NewFormItem("Name override", controls.renameEntry),
		widget.NewFormItem("Tags", controls.tagsEntry),
		widget.NewFormItem("Top of queue", controls.topOfQueue),
		widget.NewFormItem("Stop condition", controls.stopSelect),
		widget.NewFormItem("Skip hash check", controls.skipHashCheck),
		widget.NewFormItem("Content layout", controls.contentLayout),
		widget.NewFormItem("Download sequentially", controls.sequential),
		widget.NewFormItem("Download first and last pieces first", controls.firstLastPieces),
		widget.NewFormItem("Limit download rate (KiB/s)", controls.downloadLimitEntry),
		widget.NewFormItem("Limit upload rate (KiB/s)", controls.uploadLimitEntry),
	}

	return basic, advanced
}

func newAdvancedAccordion(detail fyne.CanvasObject, open bool) (*widget.Accordion, *widget.AccordionItem) {
	item := widget.NewAccordionItem("Advanced", detail)
	item.Open = open
	return widget.NewAccordion(item), item
}

// newPinnedStatus builds a status label inside a scroller that always shows
// two wrapped rows. The pinned viewport height keeps a long error from
// resizing the window, while the label still wraps and scrolls instead of
// truncating.
func newPinnedStatus() (*widget.Label, *container.Scroll) {
	status := widget.NewLabel("")
	status.Wrapping = fyne.TextWrapWord
	// The empty label measures one row, so measure a two-row text instead.
	status.SetText("\n")
	viewportHeight := status.MinSize().Height
	status.SetText("")
	scroll := container.NewVScroll(status)
	scroll.SetMinSize(fyne.NewSize(0, viewportHeight))
	return status, scroll
}

func (a *application) refreshVisibleTorrents() {
	cfg := a.controller.Config()
	a.visibleTorrents = appcore.FilterAndSortTorrents(
		a.allTorrents,
		a.filterQuery,
		a.filterField,
		a.stateFilter,
		cfg.UI.SortColumn,
		cfg.UI.SortDescending,
	)
	a.updateStateFilterOptions()
	a.pruneSelectionToVisible()
	a.ensureDetailsFocusForSelection()
	if a.tableHeader != nil {
		a.tableHeader.setSortIndicator(cfg.UI.SortColumn, cfg.UI.SortDescending)
	}
	if a.list != nil {
		a.list.Refresh()
	}
	if a.statusBar != nil {
		a.statusBar.update(a.statusModel())
	}
	a.refreshStatusIcons()
	a.syncSelectionActions()
	a.syncEmptyState()
}

// keychainWaitingText renders the status-bar hint shown while the controller's
// background retry is still trying to load credentials from the system keychain.
func keychainWaitingText(status credentials.Status) string {
	if backend := strings.TrimSpace(status.Backend); backend != "" {
		return "Waiting for system keychain (" + backend + ")…"
	}

	return "Waiting for system keychain…"
}

// noteFetchError records a fetch failure for the status bar. A typed
// CredentialUnavailableError is not a connection failure: while the background
// retry is running it becomes the waiting hint and clears any stale connection
// error, and a terminal keychain failure supersedes everything with its
// actionable message. Ordinary errors keep the first failure until a refresh
// succeeds.
func (a *application) noteFetchError(err error) {
	if err == nil {
		return
	}
	var waitErr *appcore.CredentialUnavailableError
	if errors.As(err, &waitErr) {
		if waitErr.Waiting {
			a.credentialWait = keychainWaitingText(waitErr.Status)
			a.lastError = ""

			return
		}
		// Terminal: no retry is coming, so the actionable message replaces any
		// stale waiting hint or connection error.
		message := strings.TrimSpace(waitErr.Status.Message)
		if message == "" {
			message = waitErr.Error()
		}
		a.credentialWait = ""
		a.lastError = message

		return
	}
	if strings.TrimSpace(a.lastError) != "" {
		return
	}
	// A plain failure supersedes a stale waiting hint: once the retry loop is
	// no longer reporting waiting errors, the hint would otherwise outlive it.
	a.credentialWait = ""
	a.lastError = err.Error()
}

func (a *application) refreshStatusIcons() {
	if a.connectionIcon != nil {
		status := strings.ToLower(strings.TrimSpace(a.transfer.ConnectionStatus))
		tooltip := "Connection status: " + appcore.ConnectionStatusLabel(status)
		switch status {
		case "connected":
			tooltip += ". Incoming connections are available."
		case "firewalled":
			tooltip += ". Incoming connections appear blocked."
		case "disconnected":
			tooltip += ". qBittorrent reports no peer connectivity."
		default:
			tooltip = "Connection status unavailable"
		}
		a.connectionIcon.SetState(resources.ConnectionStatusIcon(status), tooltip)
	}
	if a.slowModeIcon != nil {
		tooltip := "Slow mode: off. Alternative speed limits are disabled. Click to turn on."
		if a.serverState.UseAltSpeedLimits {
			tooltip = "Slow mode: on. Alternative speed limits are enabled. Click to turn off."
		}
		a.slowModeIcon.SetState(resources.SlowModeIcon(a.serverState.UseAltSpeedLimits), tooltip)
	}
}

// pollInterval picks the refresh cadence: the active interval while the main
// window is shown, the slower background one while it is hidden to the tray.
// currentServerVersion returns the last known qBittorrent version, or "" while
// unknown; safe for the poll goroutine to read while the UI thread updates it.
func (a *application) currentServerVersion() string {
	version, _ := a.serverVersion.Load().(string)

	return version
}

func (a *application) pollInterval() time.Duration {
	cfg := a.controller.Config()
	if a.windowVisible.Load() {
		return time.Duration(cfg.UI.ActivePollSeconds) * time.Second
	}

	return time.Duration(cfg.UI.BackgroundPollSeconds) * time.Second
}

func (a *application) pollLoop() {
	a.refreshNow()
	for {
		time.Sleep(a.pollInterval())
		a.refreshNow()
	}
}

// requestRefresh refreshes in the background: refreshNow waits for the server,
// which must not happen on the UI thread. Requests made while one is waiting for
// its turn share it, so holding F5 down doesn't flood the server.
func (a *application) requestRefresh() {
	if a.refreshQueued.Swap(true) {
		return
	}
	a.background.Go(func() {
		a.refreshTurn.Lock()
		defer a.refreshTurn.Unlock()
		// From here on the refresh may miss a change, so a new request needs
		// its own.
		a.refreshQueued.Store(false)
		a.refreshNow()
	})
}

func (a *application) refreshNow() {
	number := a.refreshStarted.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	torrents, err := a.controller.FetchTorrents(ctx)
	transfer, transferErr := a.controller.FetchTransferInfo(ctx)
	serverState, serverStateErr := a.controller.FetchServerState(ctx)

	// The server version is probed only while connected and still unknown, so a
	// healthy connection costs a single extra request; after a disconnect the
	// version is forgotten here and probed again once the connection is back.
	var serverVersion string
	var serverVersionErr error
	if err == nil && a.currentServerVersion() == "" {
		serverVersion, serverVersionErr = a.controller.FetchServerVersion(ctx)
	}

	fyne.Do(func() {
		if number < a.refreshApplied {
			return
		}
		a.refreshApplied = number
		if err == nil {
			a.allTorrents = torrents
			a.noteCompletions(torrents)
			a.lastError = ""
			a.credentialWait = ""
			a.connectionState = connectionStateConnected
			if serverVersionErr != nil {
				a.logger.Debug("load server version", "error", serverVersionErr)
			} else if version := strings.TrimSpace(serverVersion); version != "" {
				a.serverVersion.Store(version)
			}
		} else {
			a.noteFetchError(err)
			a.completions.reset()
			a.connectionState = connectionStateDisconnected
			a.serverVersion.Store("")
		}
		if transferErr == nil {
			a.transfer = transfer
		} else {
			a.noteFetchError(transferErr)
		}
		if serverStateErr == nil {
			a.serverState = serverState
			a.serverStateKnown = true
		} else {
			a.noteFetchError(serverStateErr)
		}
		if title := mainWindowTitle(a.connectionState, a.currentServerVersion()); title != a.window.Title() {
			a.window.SetTitle(title)
		}
		a.refreshVisibleTorrents()
		a.refreshActiveDetails()
		a.updateTray()
	})
}

func (a *application) runBulkAction(label string, fn func(context.Context, []string) error) {
	hashes := a.selectedHashes()
	if len(hashes) == 0 {
		dialog.ShowInformation("No selection", "Select at least one torrent first.", a.window)
		return
	}

	a.runBulkActionForHashes(label, hashes, fn)
}

func (a *application) runBulkActionForHashes(label string, hashes []string, fn func(context.Context, []string) error) {
	go func() {
		err := fn(context.Background(), hashes)
		fyne.Do(func() {
			if err != nil {
				dialog.ShowError(fmt.Errorf("%s: %w", label, err), a.window)
				return
			}
			a.requestRefresh()
		})
	}()
}

func (a *application) startSelectedTorrents() {
	a.runBulkAction("start torrents", func(ctx context.Context, hashes []string) error {
		return a.controller.StartTorrents(ctx, hashes)
	})
}

func (a *application) stopSelectedTorrents() {
	a.runBulkAction("stop torrents", func(ctx context.Context, hashes []string) error {
		return a.controller.StopTorrents(ctx, hashes)
	})
}

func (a *application) forceRecheckSelectedTorrents() {
	a.runBulkAction("force recheck torrents", func(ctx context.Context, hashes []string) error {
		return a.controller.ForceRecheckTorrents(ctx, hashes)
	})
}

func (a *application) forceReannounceSelectedTorrents() {
	a.runBulkAction("force reannounce torrents", func(ctx context.Context, hashes []string) error {
		return a.controller.ForceReannounceTorrents(ctx, hashes)
	})
}

func (a *application) openSetLocationDialog() {
	hashes := a.selectedHashes()
	if len(hashes) == 0 {
		dialog.ShowInformation("No selection", "Select at least one torrent first.", a.window)
		return
	}

	cfg := a.controller.Config()
	content, locationEntry := newSetLocationContent(cfg.UI.RecentSavePaths, a.controller.SuggestDirectories, a.controller.CheckDirectory)
	locationEntry.SetText(a.commonSelectedSavePath(hashes))

	setLocationDialog := dialog.NewCustomConfirm("Set location", "Apply", "Cancel", content, func(ok bool) {
		if !ok {
			locationEntry.Close()
			return
		}
		location := locationEntry.Text
		locationEntry.Close()
		a.runBulkActionForHashes("set torrent location", hashes, func(ctx context.Context, hashes []string) error {
			return a.controller.SetTorrentLocation(ctx, hashes, location)
		})
	}, a.window)
	setLocationDialog.SetOnClosed(func() {
		locationEntry.Close()
	})
	setLocationDialog.Resize(relativeDialogSize(a.window.Canvas().Size(), setLocationDialog.MinSize(), 0.85))
	setLocationDialog.Show()
}

// newSetLocationContent builds the Set location dialog body: the save location
// form above a fixed-size status, so a message never resizes the dialog.
func newSetLocationContent(recentPaths []string, fetcher autocompleteFetcher, check func(context.Context, string) error) (fyne.CanvasObject, *pathAutocompleteEntry) {
	status, statusScroll := newPinnedStatus()
	entry := newPathAutocompleteEntry(recentPaths, fetcher, func(message string) {
		status.SetText(message)
		statusScroll.ScrollToTop()
	})
	entry.checkDirectory = check
	content := container.NewVBox(
		widget.NewForm(widget.NewFormItem("Save location", entry)),
		statusScroll,
	)
	return content, entry
}

func (a *application) openRenameTorrentDialog() {
	torrent, ok := a.selectedRenameTarget()
	if !ok {
		dialog.ShowInformation("No torrent selected", "Select exactly one torrent first.", a.window)
		return
	}

	hash := torrent.Hash
	newRenameDialog(a.window, renameDialogSpec{
		title:   "Rename torrent",
		initial: torrent.Name,
		failure: "rename torrent",
		submit: func(name string) error {
			ctx, cancel := context.WithTimeout(context.Background(), renameRequestTimeout)
			defer cancel()

			return a.controller.RenameTorrent(ctx, hash, name)
		},
		done: func(_ string, err error) {
			if err == nil {
				a.requestRefresh()
			}
		},
	}).show()
}

func relativeDialogSize(parent fyne.Size, min fyne.Size, widthRatio float32) fyne.Size {
	if parent.Width <= 0 || widthRatio <= 0 {
		return min
	}

	width := parent.Width * widthRatio
	if width < min.Width {
		width = min.Width
	}

	return fyne.NewSize(width, min.Height)
}

func (a *application) copySelectedTorrentNames() {
	content, ok := a.selectedTorrentNamesText()
	if !ok || a.fyApp == nil {
		return
	}
	a.fyApp.Clipboard().SetContent(content)
}

func (a *application) copySelectedTorrentMagnetLinks() {
	content, ok := a.selectedTorrentMagnetLinksText()
	if !ok || a.fyApp == nil {
		return
	}
	a.fyApp.Clipboard().SetContent(content)
}

func (a *application) selectedTorrentNamesText() (string, bool) {
	hashes := a.selectedHashes()
	if len(hashes) == 0 {
		return "", false
	}

	names := make([]string, 0, len(hashes))
	for _, hash := range hashes {
		torrent, ok := a.findTorrentByHash(hash)
		if !ok {
			continue
		}
		names = append(names, torrent.Name)
	}
	if len(names) == 0 {
		return "", false
	}

	return strings.Join(names, "\n"), true
}

func (a *application) selectedTorrentMagnetLinksText() (string, bool) {
	hashes := a.selectedHashes()
	if len(hashes) == 0 {
		return "", false
	}

	links := make([]string, 0, len(hashes))
	for _, hash := range hashes {
		torrent, ok := a.findTorrentByHash(hash)
		if !ok || strings.TrimSpace(torrent.MagnetURI) == "" {
			continue
		}
		links = append(links, torrent.MagnetURI)
	}
	if len(links) == 0 {
		return "", false
	}

	return strings.Join(links, "\n"), true
}

func (a *application) commonSelectedSavePath(hashes []string) string {
	var common string
	for _, hash := range hashes {
		torrent, ok := a.findTorrentByHash(hash)
		if !ok {
			return ""
		}
		savePath := strings.TrimSpace(torrent.SavePath)
		if savePath == "" {
			return ""
		}
		if common == "" {
			common = savePath
			continue
		}
		if savePath != common {
			return ""
		}
	}
	return common
}

func (a *application) selectedRenameTarget() (qbt.Torrent, bool) {
	if len(a.selection) != 1 {
		return qbt.Torrent{}, false
	}

	for hash := range a.selection {
		return a.findTorrentByHash(hash)
	}

	return qbt.Torrent{}, false
}

func (a *application) confirmDelete() {
	a.confirmDeleteWith(false)
}

// confirmDeleteWith asks before removing the selected torrents; removeFiles
// pre-ticks "Also remove content files" (Shift+Del).
func (a *application) confirmDeleteWith(removeFiles bool) {
	hashes := a.selectedHashes()
	if len(hashes) == 0 {
		dialog.ShowInformation("No selection", "Select at least one torrent first.", a.window)
		return
	}

	deleteFiles := widget.NewCheck("Also remove content files", nil)
	deleteFiles.SetChecked(removeFiles)
	message := fmt.Sprintf("Remove %d selected torrents?", len(hashes))
	if len(hashes) == 1 {
		if torrent, ok := a.findTorrentByHash(hashes[0]); ok {
			message = fmt.Sprintf("Remove torrent %q?", torrent.Name)
		}
	}

	content := container.NewVBox(
		widget.NewLabel(message),
		deleteFiles,
	)

	confirm := dialog.NewCustomConfirm("Remove torrents", "Remove", "Cancel", content, func(ok bool) {
		if !ok {
			return
		}
		go func() {
			err := a.controller.DeleteTorrents(context.Background(), hashes, deleteFiles.Checked)
			fyne.Do(func() {
				if err != nil {
					dialog.ShowError(err, a.window)
					return
				}
				for _, hash := range hashes {
					delete(a.selection, hash)
				}
				if len(a.selection) == 0 {
					a.selectionAnchor = ""
				}
				a.requestRefresh()
			})
		}()
	}, a.window)
	confirm.Show()
}

func (a *application) applyTorrentSelection(hash string, modifier fyne.KeyModifier) {
	if strings.TrimSpace(hash) == "" {
		return
	}

	switch {
	case modifier&fyne.KeyModifierShift != 0:
		a.selectTorrentRange(hash)
	case modifier&(fyne.KeyModifierControl|fyne.KeyModifierSuper) != 0:
		a.toggleTorrentSelection(hash)
	default:
		a.selectOnlyTorrent(hash)
	}
	a.refreshTorrentSelection()
	a.ensureDetailsFocusForSelection()
}

func (a *application) prepareTorrentContextSelection(hash string) {
	if strings.TrimSpace(hash) == "" {
		return
	}
	if a.selection[hash] {
		return
	}
	a.selectOnlyTorrent(hash)
	a.refreshTorrentSelection()
	a.ensureDetailsFocusForSelection()
}

func (a *application) selectOnlyTorrent(hash string) {
	a.selection = map[string]bool{hash: true}
	a.selectionAnchor = hash
}

func (a *application) toggleTorrentSelection(hash string) {
	if a.selection == nil {
		a.selection = map[string]bool{}
	}
	if a.selection[hash] {
		delete(a.selection, hash)
		if len(a.selection) == 0 {
			a.selectionAnchor = ""
			return
		}
		if a.selectionAnchor == hash {
			a.selectionAnchor = ""
			for _, torrent := range a.visibleTorrents {
				if a.selection[torrent.Hash] {
					a.selectionAnchor = torrent.Hash

					break
				}
			}
		}
		return
	}
	a.selection[hash] = true
	a.selectionAnchor = hash
}

func (a *application) selectTorrentRange(hash string) {
	anchorIndex := a.visibleTorrentIndex(a.selectionAnchor)
	targetIndex := a.visibleTorrentIndex(hash)
	if anchorIndex < 0 || targetIndex < 0 {
		a.selectOnlyTorrent(hash)
		return
	}
	if a.selection == nil {
		a.selection = map[string]bool{}
	}
	clear(a.selection)
	if anchorIndex > targetIndex {
		anchorIndex, targetIndex = targetIndex, anchorIndex
	}
	for index := anchorIndex; index <= targetIndex; index++ {
		a.selection[a.visibleTorrents[index].Hash] = true
	}
}

func (a *application) visibleTorrentIndex(hash string) int {
	if strings.TrimSpace(hash) == "" {
		return -1
	}
	for index, torrent := range a.visibleTorrents {
		if torrent.Hash == hash {
			return index
		}
	}
	return -1
}

func (a *application) pruneSelectionToVisible() {
	if len(a.selection) == 0 {
		a.selectionAnchor = ""
		return
	}
	visible := make(map[string]struct{}, len(a.visibleTorrents))
	for _, torrent := range a.visibleTorrents {
		visible[torrent.Hash] = struct{}{}
	}
	for hash := range a.selection {
		if _, ok := visible[hash]; ok {
			continue
		}
		delete(a.selection, hash)
	}
	if len(a.selection) == 0 {
		a.selectionAnchor = ""
		return
	}
	if _, ok := visible[a.selectionAnchor]; !ok {
		a.selectionAnchor = ""
		for _, torrent := range a.visibleTorrents {
			if a.selection[torrent.Hash] {
				a.selectionAnchor = torrent.Hash

				break
			}
		}
	}
}

// refreshTorrentSelection repaints the selection highlight. The list cannot do
// this cheaply: List.Refresh re-renders every visible row inside the tap
// handler, and List.RefreshItem runs the same full renderer refresh plus the
// one row, so a plain selection switch paid for the whole table. Rows recycle,
// so scanning the tracked row widgets and toggling only the changed selection
// backgrounds touches exactly the affected rows.
func (a *application) refreshTorrentSelection() {
	for _, row := range a.listRows {
		row.setSelected(a.selection[row.hash])
	}
	a.syncSelectionActions()
	if a.statusBar != nil {
		a.statusBar.update(a.statusModel())
	}
}

func (a *application) selectedHashes() []string {
	if len(a.selection) == 0 {
		return nil
	}

	hashes := make([]string, 0, len(a.selection))
	seen := make(map[string]struct{}, len(a.selection))
	for _, torrent := range a.visibleTorrents {
		if !a.selection[torrent.Hash] {
			continue
		}
		hashes = append(hashes, torrent.Hash)
		seen[torrent.Hash] = struct{}{}
	}
	for _, torrent := range a.allTorrents {
		if !a.selection[torrent.Hash] {
			continue
		}
		if _, ok := seen[torrent.Hash]; ok {
			continue
		}
		hashes = append(hashes, torrent.Hash)
		seen[torrent.Hash] = struct{}{}
	}
	return hashes
}

func (a *application) findTorrentByHash(hash string) (qbt.Torrent, bool) {
	for _, torrent := range a.allTorrents {
		if torrent.Hash == hash {
			return torrent, true
		}
	}
	return qbt.Torrent{}, false
}

func (a *application) updateTray() {
	if !a.trayAvailable {
		return
	}
	label := fmt.Sprintf("Down %s | Up %s", appcore.HumanSpeed(a.transfer.DownloadSpeed), appcore.HumanSpeed(a.transfer.UploadSpeed))
	fyne.Do(func() {
		a.trayState.speedItem.Label = label
		a.syncTraySlowMode()
		a.trayState.desktopApp.SetSystemTrayMenu(a.trayMenu())
		systray.SetTooltip(label)
	})
}

func statusColor(state string) color.Color {
	switch appcore.StatusLabel(state) {
	case "Downloading":
		return color.NRGBA{R: 0x0a, G: 0x6c, B: 0xcc, A: 0xff}
	case "Seeding", "Completed":
		return color.NRGBA{R: 0x1e, G: 0x7e, B: 0x3e, A: 0xff}
	case "Stopped":
		return color.NRGBA{R: 0x64, G: 0x6d, B: 0x78, A: 0xff}
	case "Checking", "Metadata", "Queued":
		return color.NRGBA{R: 0xe0, G: 0x9f, B: 0x1f, A: 0xff}
	case "Error", "Missing files":
		return color.NRGBA{R: 0xc9, G: 0x2a, B: 0x2a, A: 0xff}
	default:
		return color.NRGBA{R: 0x49, G: 0x5a, B: 0x6a, A: 0xff}
	}
}

func optionalNumberValidator(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	return numberValidator(raw)
}

func numberValidator(raw string) error {
	_, err := parsePositiveInt(raw)
	return err
}

func parsePositiveInt(raw string) (int, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return 0, fmt.Errorf("value is required")
	}
	n, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("must be a whole number")
	}
	if n <= 0 {
		return 0, fmt.Errorf("must be greater than zero")
	}
	return n, nil
}

func mergeUnique(primary []string, secondary []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(primary)+len(secondary))
	for _, item := range append(primary, secondary...) {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		key := strings.ToLower(item)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, item)
	}
	return out
}
