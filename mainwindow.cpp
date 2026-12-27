#include "mainwindow.h"

#include <QVBoxLayout>
#include <QHBoxLayout>
#include <QHeaderView>
#include <QKeyEvent>
#include <QMouseEvent>
#include <QCloseEvent>
#include <QMenu>
#include <QShortcut>
#include <QScreen>
#include <QGuiApplication>
#include <QApplication>
#include <QNetworkRequest>
#include <QNetworkReply>
#include <QUrl>
#include <QJsonDocument>
#include <QJsonObject>
#include <QJsonArray>
#include <QDate>
#include <QTime>
#include <algorithm>

MainWindow::MainWindow(QWidget *parent)
    : QMainWindow(parent), m_bridge(new TdxBridge(this)), m_hotNam(new QNetworkAccessManager(this)),
      m_autoTimer(new QTimer(this)), m_watchlistQuoteTimer(new QTimer(this)), m_limitUpTimer(new QTimer(this)) {
    setWindowTitle("通达信同类自选");
    setupUi();
    applyTdxClassicTheme();

    const QRect avail = QGuiApplication::primaryScreen()->availableGeometry();
    if (m_alwaysOnTop) setWindowFlag(Qt::WindowStaysOnTopHint, true);
    setGeometry(avail.right() - 172 + 1, avail.top(), 172, avail.height());

    connect(m_bridge, &TdxBridge::activeStockDetected, this, &MainWindow::onActiveStockDetected);
    connect(m_bridge, &TdxBridge::viewStateChanged, this,
            [this](bool isKlineView, const QString &viewLabel, const QString &rawBracket) {
        m_tdxInKlineView = isKlineView;
        m_tdxViewLabel = viewLabel;
        m_tdxRawBracket = rawBracket;
        syncVisibilityWithTdxForeground();
    });
    connect(m_bridge, &TdxBridge::quotesBatchReady, this, &MainWindow::onQuotesBatchReady);
    connect(m_bridge, &TdxBridge::limitUpSnapshotReady, this, &MainWindow::onLimitUpSnapshotReady);
    connect(m_bridge, &TdxBridge::statusMessage, this, [this](const QString &msg) {
        m_statusLbl->setText(msg);
    });

    m_autoTimer->setInterval(3000);
    connect(m_autoTimer, &QTimer::timeout, this, &MainWindow::onRefreshPeers);
    m_autoTimer->start();

    // Background full-watchlist live quote refresh (keeps all ~140 watchlist stocks & deviations live)
    m_watchlistQuoteTimer->setInterval(5000);
    connect(m_watchlistQuoteTimer, &QTimer::timeout, this, &MainWindow::onRefreshAllWatchlist);
    m_watchlistQuoteTimer->start();

    m_limitUpTimer->setInterval(20000);
    connect(m_limitUpTimer, &QTimer::timeout, this, [this]() {
        if (m_limitUpMode || m_limitUpHudEnabled) {
            const QString dt = m_limitUpHud ? m_limitUpHud->selectedDate() : QString();
            m_bridge->fetchLimitUpSnapshot(QStringLiteral("http://127.0.0.1:18900/api/limit-up"), dt);
        }
    });
    m_limitUpTimer->start();

    auto *scLimitUp = new QShortcut(QKeySequence("Ctrl+L"), this);
    connect(scLimitUp, &QShortcut::activated, this, [this]() {
        m_btnLimitUp->setChecked(!m_btnLimitUp->isChecked());
    });

    // Cmd+D: quick add current stock to Tongdaxin watchlist (zxg.blk) under its hottest board
    auto *scAddZxg = new QShortcut(QKeySequence("Ctrl+D"), this);
    connect(scAddZxg, &QShortcut::activated, this, [this]() {
        if (m_activeStockKey.isEmpty()) return;
        QString nm = m_bridge->stockName(m_activeStockKey);
        if (nm.isEmpty()) {
            for (const auto &it : m_hotPeers) { if (it.key == m_activeStockKey) { nm = it.name; break; } }
        }
        QString cat;
        if (m_hotFallbackActive && !m_hotBoards.isEmpty() && m_hotBoardIdx >= 0 && m_hotBoardIdx < m_hotBoards.size()) {
            cat = m_hotBoards[m_hotBoardIdx].name;
        }
        addStockToWatchlistWithCategory(m_activeStockKey, nm, cat);
    });

    // Cmd+B shortcut toggles Frameless Embedded Mode (Scheme 1 <-> Scheme 2)
    auto *scFrameless = new QShortcut(QKeySequence("Ctrl+B"), this);
    connect(scFrameless, &QShortcut::activated, this, [this]() {
        m_btnFrameless->setChecked(!m_btnFrameless->isChecked());
    });

    // Pure click-through top-left deviation HUD + interactive same-sector limit-up HUD + bottom-right menu button
    m_hud = new HudOverlay(nullptr);
    connect(m_hud, &HudOverlay::deviationUpdated, this, [this](const QString &key) {
        if (!m_limitUpMode && m_peerQuotes.contains(key)) {
            rebuildPeerTable();
        }
        if (m_limitUpHud) {
            m_limitUpHud->refreshDeviationBadges();
        }
    });

    m_limitUpHud = new LimitUpHudPanel(m_hud, nullptr);
    connect(m_limitUpHud, &LimitUpHudPanel::stockClicked, this, [this](const QString &key) {
        switchToPeer(key);
    });
    connect(m_limitUpHud, &LimitUpHudPanel::addToWatchlistRequested, this,
            [this](const QString &key, const QString &name, const QString &plate) {
        addStockToWatchlistWithCategory(key, name, plate);
    });
    connect(m_limitUpHud, &LimitUpHudPanel::dateChanged, this, [this](const QString &dateStr) {
        m_bridge->fetchLimitUpSnapshot(QStringLiteral("http://127.0.0.1:18900/api/limit-up"), dateStr);
    });
    connect(m_limitUpHud, &LimitUpHudPanel::refreshRequested, this, [this]() {
        const QString dt = m_limitUpHud ? m_limitUpHud->selectedDate() : QString();
        m_bridge->fetchLimitUpSnapshot(QStringLiteral("http://127.0.0.1:18900/api/limit-up"), dt);
    });
    connect(m_limitUpHud, &LimitUpHudPanel::hideRequested, this, [this]() {
        m_limitUpHudEnabled = false;
        syncVisibilityWithTdxForeground();
    });

    m_floatBtn = new FloatingMenuButton(nullptr);
    connect(m_floatBtn, &FloatingMenuButton::menuRequested, this, &MainWindow::showCapsuleMenu);

    // Follow Tongdaxin / Parallels foreground & background state on macOS
    m_fgWatcher = new MacForegroundWatcher(this);
    m_tdxFrontmost = m_fgWatcher->isTdxOrSelfFrontmost();
    connect(m_fgWatcher, &MacForegroundWatcher::foregroundChanged, this,
            [this](bool isTdxOrSelf, const QString &, const QString &) {
        m_tdxFrontmost = isTdxOrSelf;
        syncVisibilityWithTdxForeground();
    });
    connect(m_fgWatcher, &MacForegroundWatcher::selfActivatedFromExternal, this, [this]() {
        if (m_drawerOpen && isVisible()) {
            MacForegroundWatcher::bringTdxWithSelfToFront(this);
        }
    });
    if (m_tdxFrontmost) {
        m_floatBtn->show();
        MacForegroundWatcher::setWindowFloating(m_floatBtn, m_alwaysOnTop, true);
        if (m_hudEnabled && m_tdxInKlineView) {
            m_hud->show();
            MacForegroundWatcher::setWindowFloating(m_hud, m_alwaysOnTop, true);
        }
        if (m_limitUpHud && m_limitUpHudEnabled && m_tdxInKlineView) {
            m_limitUpHud->show();
            MacForegroundWatcher::setWindowFloating(m_limitUpHud, m_alwaysOnTop, true);
        }
    }

    auto *scHud = new QShortcut(QKeySequence("Ctrl+U"), this);
    connect(scHud, &QShortcut::activated, this, [this]() {
        m_btnHud->setChecked(!m_btnHud->isChecked());
    });
    auto *scHudAlpha = new QShortcut(QKeySequence("Ctrl+Shift+U"), this);
    connect(scHudAlpha, &QShortcut::activated, this, [this]() {
        if (m_hud) {
            m_hud->cycleOpacity();
            if (m_limitUpHud) m_limitUpHud->setHudOpacity(m_hud->hudOpacity());
            m_statusLbl->setText("HUD 透明度: " + m_hud->opacityLabel());
        }
    });

    QTimer::singleShot(80, this, [this]() {
        QString err;
        if (!m_bridge->loadWatchlistCategories(false, err)) {
            m_statusLbl->setText("错误: " + err);
            return;
        }
        if (m_bridge->startWatcher(err)) {
            if (m_hud) {
                m_hud->setAgentVmIp(m_bridge->vmIp());
                m_hud->prewarmWatchlist(m_bridge->watchlistKeys());
            }
            onRefreshAllWatchlist();
            if (m_limitUpMode || m_limitUpHudEnabled) {
                m_bridge->fetchLimitUpSnapshot();
            }
            m_statusLbl->setText(QString("就绪 · 自选%1只 · ⌘B切无框").arg(m_bridge->watchlistCount()));
        } else {
            m_statusLbl->setText("错误: " + err);
        }
    });
}

void MainWindow::setupUi() {
    auto *central = new QWidget(this);
    central->setObjectName("tdxRoot");
    auto *root = new QVBoxLayout(central);
    root->setContentsMargins(2, 2, 2, 2);
    root->setSpacing(0);
    setCentralWidget(central);

    // 1. Classic TDX Top Stock & Category Header (Draggable in Frameless Mode)
    m_headerBar = new QWidget();
    m_headerBar->setObjectName("tdxHeader");
    m_headerBar->installEventFilter(this);
    auto *hdrLay = new QHBoxLayout(m_headerBar);
    hdrLay->setContentsMargins(6, 4, 6, 4);
    hdrLay->setSpacing(4);

    m_stockTitleLbl = new QLabel("等待通达信...");
    m_stockTitleLbl->setStyleSheet("color: #FFFF00; font-size: 13px; font-weight: bold; border: none; background: transparent;");

    m_categoryLbl = new QLabel("[--]");
    m_categoryLbl->setStyleSheet("color: #00FFFF; font-size: 12px; font-weight: bold; border: none; background: transparent;");
    m_categoryLbl->setAlignment(Qt::AlignRight | Qt::AlignVCenter);
    m_categoryLbl->installEventFilter(this);
    m_categoryLbl->setToolTip("非自选股热板块状态下点击可切换关联题材");

    hdrLay->addWidget(m_stockTitleLbl, 1);
    hdrLay->addWidget(m_categoryLbl);
    root->addWidget(m_headerBar);

    // 2. Ultra-compact TDX-style Flat Control Strip (Zero Emojis)
    auto *ctrlBar = new QWidget();
    ctrlBar->setObjectName("tdxCtrlBar");
    auto *ctrlRow = new QHBoxLayout(ctrlBar);
    ctrlRow->setContentsMargins(3, 2, 3, 2);
    ctrlRow->setSpacing(2);

    m_btnFollow = new QPushButton("跟");
    m_btnFollow->setCheckable(true);
    m_btnFollow->setChecked(true);
    m_btnFollow->setToolTip("自动跟随通达信当前股");
    connect(m_btnFollow, &QPushButton::toggled, this, [this](bool on) { m_followEnabled = on; });

    m_btnLock = new QPushButton("锁");
    m_btnLock->setCheckable(true);
    m_btnLock->setToolTip("锁定当前分类列表不跳走");
    connect(m_btnLock, &QPushButton::toggled, this, [this](bool on) { m_lockCategory = on; });

    m_btnOnTop = new QPushButton("顶");
    m_btnOnTop->setCheckable(true);
    m_btnOnTop->setChecked(m_alwaysOnTop);
    m_btnOnTop->setToolTip("窗口与底栏 HUD 同步置顶");
    connect(m_btnOnTop, &QPushButton::toggled, this, &MainWindow::onToggleAlwaysOnTop);

    m_btnFrameless = new QPushButton("无框");
    m_btnFrameless->setCheckable(true);
    m_btnFrameless->setToolTip("切换无边框嵌入模式 (⌘B) · 拖动顶部可移动");
    connect(m_btnFrameless, &QPushButton::toggled, this, &MainWindow::onToggleFrameless);

    m_btnHud = new QPushButton("HUD");
    m_btnHud->setCheckable(true);
    m_btnHud->setChecked(m_hudEnabled);
    m_btnHud->setToolTip("全屏透明穿透抬头显示 (⌘U 开关 · ⌘⇧U 调透明度)");
    connect(m_btnHud, &QPushButton::toggled, this, &MainWindow::onToggleHud);

    m_btnLimitUp = new QPushButton("板");
    m_btnLimitUp->setCheckable(true);
    m_btnLimitUp->setToolTip("切换实时涨停/炸板/跌停分析 (⌘L · 右键选池/题材)");
    connect(m_btnLimitUp, &QPushButton::toggled, this, &MainWindow::onToggleLimitUpMode);

    auto *btnSync = new QPushButton("刷");
    btnSync->setToolTip("重新同步通达信自选股 / 刷新涨停");
    connect(btnSync, &QPushButton::clicked, this, [this]() {
        if (m_limitUpMode) {
            m_statusLbl->setText("刷新实时涨停中...");
            m_bridge->fetchLimitUpSnapshot();
        } else {
            onForceSyncCache();
        }
    });

    // Keep OnTop / Frameless / HUD toggle buttons hidden off-bar so shortcuts & context menu work seamlessly
    m_btnOnTop->hide();
    m_btnFrameless->hide();
    m_btnHud->hide();

    ctrlRow->addWidget(m_btnFollow, 1);
    ctrlRow->addWidget(m_btnLock, 1);
    ctrlRow->addWidget(m_btnLimitUp, 1);
    ctrlRow->addWidget(btnSync, 1);
    root->addWidget(ctrlBar);

    // 3. Classic TDX Stats Bar
    m_statLbl = new QLabel("均 --  涨0/跌0");
    m_statLbl->setObjectName("tdxStatBar");
    root->addWidget(m_statLbl);

    // 3b. Limit-Up Quick Sub-view Bar (Scheme 2: hidden unless in Limit-Up mode)
    m_limitUpBar = new QWidget();
    m_limitUpBar->setObjectName("tdxLimitUpBar");
    auto *luLay = new QHBoxLayout(m_limitUpBar);
    luLay->setContentsMargins(3, 2, 3, 2);
    luLay->setSpacing(2);

    auto makeLuBtn = [this](const QString &txt, const QString &view) {
        auto *b = new QPushButton(txt);
        b->setCheckable(true);
        b->setFixedHeight(19);
        connect(b, &QPushButton::clicked, this, [this, view]() {
            if (view == "plate") m_limitUpPlateFilter.clear();
            setLimitUpView(view);
        });
        return b;
    };
    m_btnLuPlate = makeLuBtn("题材", "plate");
    m_btnLuPlate->setChecked(true);
    m_btnLuLbc   = makeLuBtn("梯队", "lbc");
    m_btnLuZb    = makeLuBtn("炸0", "zb");
    m_btnLuDt    = makeLuBtn("跌0", "dt");
    luLay->addWidget(m_btnLuPlate, 1);
    luLay->addWidget(m_btnLuLbc, 1);
    luLay->addWidget(m_btnLuZb, 1);
    luLay->addWidget(m_btnLuDt, 1);
    m_limitUpBar->hide();
    root->addWidget(m_limitUpBar);

    // 4. Classic TDX High-Density Peer Table (slim 3 columns for 172px narrow bar: 名称 | 涨幅% | 额)
    m_peerTable = new QTableWidget(0, 3);
    m_peerTable->setHorizontalHeaderLabels({"名称", "涨幅%", "额"});
    m_peerTable->verticalHeader()->setVisible(false);
    m_peerTable->verticalHeader()->setDefaultSectionSize(22);
    m_peerTable->setSelectionBehavior(QAbstractItemView::SelectRows);
    m_peerTable->setSelectionMode(QAbstractItemView::SingleSelection);
    m_peerTable->setEditTriggers(QAbstractItemView::NoEditTriggers);
    m_peerTable->setShowGrid(true);
    m_peerTable->setContextMenuPolicy(Qt::CustomContextMenu);
    m_peerTable->horizontalHeader()->setSectionResizeMode(0, QHeaderView::Stretch);
    m_peerTable->setColumnWidth(1, 52);
    m_peerTable->setColumnWidth(2, 38);
    m_peerTable->installEventFilter(this);

    connect(m_peerTable, &QTableWidget::cellClicked, this, [this](int row, int) {
        if (auto *it = m_peerTable->item(row, 0)) {
            const QString key = it->data(Qt::UserRole).toString();
            if (!key.isEmpty()) switchToPeer(key);
        }
    });
    connect(m_peerTable, &QTableWidget::customContextMenuRequested, this, &MainWindow::onTableContextMenu);
    root->addWidget(m_peerTable, 1);

    // 4b. Limit-Up Bottom Reason Strip (Scheme 3: live reason when scanning with Up/Down)
    m_reasonBar = new QLabel("选中涨停股查看题材与涨停逻辑");
    m_reasonBar->setObjectName("tdxReasonBar");
    m_reasonBar->setWordWrap(true);
    m_reasonBar->setFixedHeight(48);
    m_reasonBar->setAlignment(Qt::AlignLeft | Qt::AlignTop);
    m_reasonBar->hide();
    root->addWidget(m_reasonBar);

    // 5. Classic TDX Bottom View-State & Status Strips
    m_viewStateLbl = new QLabel("视图: 检测中...");
    m_viewStateLbl->setObjectName("tdxViewStateBar");
    root->addWidget(m_viewStateLbl);

    m_statusLbl = new QLabel("连接中...");
    m_statusLbl->setObjectName("tdxStatusBar");
    root->addWidget(m_statusLbl);
}

void MainWindow::applyTdxClassicTheme() {
    setStyleSheet(R"(
        QMainWindow, QWidget {
            background-color: #000000;
            color: #D4D4D4;
            font-family: "PingFang SC", "SimHei", "Helvetica Neue", sans-serif;
        }
        QWidget#tdxRoot {
            background-color: #000000;
            border: 1px solid #800000;
        }
        QWidget#tdxHeader {
            background-color: #100000;
            border-bottom: 1px solid #660000;
        }
        QWidget#tdxCtrlBar {
            background-color: #0A0A0A;
            border-bottom: 1px solid #333333;
        }
        QLabel#tdxStatBar {
            background-color: #000000;
            border-bottom: 1px solid #440000;
            padding: 3px 6px;
            font-size: 11px;
            color: #B0B0B0;
        }
        QWidget#tdxLimitUpBar {
            background-color: #080808;
            border-bottom: 1px solid #440000;
        }
        QLabel#tdxReasonBar {
            background-color: #0B0B10;
            border-top: 1px solid #660000;
            padding: 3px 6px;
            font-size: 11px;
            color: #D0D8E4;
        }
        QLabel#tdxViewStateBar {
            background-color: #0E0E0E;
            border-top: 1px solid #440000;
            padding: 2px 6px;
            font-size: 11px;
            color: #FFD700;
        }
        QLabel#tdxStatusBar {
            background-color: #0A0A0A;
            border-top: 1px solid #2A0000;
            padding: 2px 6px;
            font-size: 10px;
            color: #888888;
        }
        QPushButton {
            background-color: #141414;
            border: 1px solid #3A3A3A;
            border-radius: 0px;
            padding: 2px 5px;
            color: #CCCCCC;
            font-size: 11px;
            min-height: 18px;
        }
        QPushButton:hover {
            border-color: #B00000;
            color: #FFFF00;
        }
        QPushButton:checked {
            background-color: #7A0000;
            border: 1px solid #CC0000;
            color: #FFFF00;
            font-weight: bold;
        }
        QTableWidget {
            background-color: #000000;
            border: none;
            gridline-color: #1C1C1C;
            selection-background-color: #000078;
            selection-color: #FFFF00;
            font-size: 12px;
            outline: none;
        }
        QHeaderView::section {
            background-color: #0D0D0D;
            color: #A0A0A0;
            border: none;
            border-right: 1px solid #222222;
            border-bottom: 1px solid #660000;
            padding: 3px 4px;
            font-size: 11px;
            font-weight: normal;
        }
        QScrollBar:vertical {
            background: #0A0A0A;
            width: 8px;
            margin: 0px;
        }
        QScrollBar::handle:vertical {
            background: #333333;
            min-height: 24px;
        }
        QScrollBar::handle:vertical:hover {
            background: #660000;
        }
        QScrollBar::add-line:vertical, QScrollBar::sub-line:vertical {
            height: 0px;
        }
    )");
}

void MainWindow::applyWindowFlags() {
    const QRect curGeom = geometry();
    Qt::WindowFlags f = Qt::Window;
    if (m_frameless) f |= Qt::FramelessWindowHint;
    if (m_alwaysOnTop) f |= Qt::WindowStaysOnTopHint;
    setWindowFlags(f);
    setGeometry(curGeom);
    show();
    raise();
}

void MainWindow::updateViewStateLabel() {
    if (!m_viewStateLbl) return;
    const bool hudShown = m_hud && m_hud->isVisible();
    const QString viewCol = m_tdxInKlineView ? "#00E676" : "#FF9800";
    const QString hudCol = hudShown ? "#00FFFF" : "#777777";
    const QString hudTxt = !m_hudEnabled ? "关" : (hudShown ? "显" : "隐");
    QString rawPart;
    if (!m_tdxRawBracket.isEmpty()) {
        int dash = m_tdxRawBracket.indexOf('-');
        QString prefix = dash > 0 ? m_tdxRawBracket.left(dash) : m_tdxRawBracket;
        if (prefix != m_tdxViewLabel) {
            rawPart = QString(" <span style='color:#888888'>(%1)</span>").arg(prefix.left(8).toHtmlEscaped());
        }
    }
    m_viewStateLbl->setText(
        QString("视图: <b style='color:%1'>%2</b>%3 · <span style='color:%4'>HUD:%5</span>")
            .arg(viewCol, m_tdxViewLabel.toHtmlEscaped(), rawPart, hudCol, hudTxt));
    if (!m_tdxRawBracket.isEmpty()) {
        m_viewStateLbl->setToolTip("通达信窗口标题: [" + m_tdxRawBracket + "]");
    }
}

void MainWindow::syncVisibilityWithTdxForeground() {
    if (m_hud) {
        const bool shouldShowHud = m_hudEnabled && m_tdxFrontmost && m_tdxInKlineView;
        if (shouldShowHud) {
            if (!m_hud->isVisible()) m_hud->show();
            MacForegroundWatcher::setWindowFloating(m_hud, m_alwaysOnTop, true);
        } else {
            if (m_hud->isVisible()) m_hud->hide();
        }
    }
    if (m_limitUpHud) {
        const bool shouldShowLuHud = m_hudEnabled && m_limitUpHudEnabled && m_tdxFrontmost && m_tdxInKlineView;
        if (shouldShowLuHud) {
            if (!m_limitUpHud->isVisible()) m_limitUpHud->show();
            MacForegroundWatcher::setWindowFloating(m_limitUpHud, m_alwaysOnTop, true);
        } else {
            if (m_limitUpHud->isVisible()) m_limitUpHud->hide();
        }
    }
    if (m_floatBtn) {
        if (m_tdxFrontmost) {
            if (!m_floatBtn->isVisible()) m_floatBtn->show();
            MacForegroundWatcher::setWindowFloating(m_floatBtn, m_alwaysOnTop, true);
        } else {
            if (m_floatBtn->isVisible()) m_floatBtn->hide();
        }
    }

    const bool winActive = m_drawerOpen && isVisible() && !isMinimized();
    if (winActive) {
        if (m_tdxFrontmost) {
            if (m_alwaysOnTop) {
                MacForegroundWatcher::setWindowFloating(this, true, true);
            }
        } else {
            MacForegroundWatcher::setWindowFloating(this, false, false);
        }
    }
    updateViewStateLabel();
}

void MainWindow::onToggleAlwaysOnTop(bool checked) {
    m_alwaysOnTop = checked;
    if (m_hud) m_hud->setAlwaysOnTop(checked);
    if (m_limitUpHud) m_limitUpHud->setAlwaysOnTop(checked);
    applyWindowFlags();
    syncVisibilityWithTdxForeground();
}

void MainWindow::onToggleFrameless(bool checked) {
    m_frameless = checked;
    m_btnFrameless->setText(checked ? "有框" : "无框");
    applyWindowFlags();
    syncVisibilityWithTdxForeground();
}

void MainWindow::onToggleHud(bool checked) {
    m_hudEnabled = checked;
    if (!m_hud) return;
    if (checked) {
        m_hud->reloadMarketBreadth();
    }
    syncVisibilityWithTdxForeground();
}

void MainWindow::showEvent(QShowEvent *event) {
    QMainWindow::showEvent(event);
    QTimer::singleShot(0, this, &MainWindow::syncVisibilityWithTdxForeground);
}

void MainWindow::hideEvent(QHideEvent *event) {
    QMainWindow::hideEvent(event);
    if (m_hud) m_hud->hide();
}

void MainWindow::changeEvent(QEvent *event) {
    QMainWindow::changeEvent(event);
    if (event->type() == QEvent::WindowStateChange) {
        syncVisibilityWithTdxForeground();
    }
}

void MainWindow::closeEvent(QCloseEvent *event) {
    if (!m_quitting) {
        // Closing the drawer only hides it; the compact deviation capsule stays alive
        m_drawerOpen = false;
        hide();
        event->ignore();
        return;
    }
    if (m_hud) {
        m_hud->close();
        m_hud->deleteLater();
        m_hud = nullptr;
    }
    if (m_limitUpHud) {
        m_limitUpHud->close();
        m_limitUpHud->deleteLater();
        m_limitUpHud = nullptr;
    }
    if (m_floatBtn) {
        m_floatBtn->close();
        m_floatBtn->deleteLater();
        m_floatBtn = nullptr;
    }
    QMainWindow::closeEvent(event);
}

void MainWindow::mousePressEvent(QMouseEvent *event) {
    if (m_frameless && event->button() == Qt::LeftButton) {
        m_dragging = true;
        m_dragOffset = event->globalPosition().toPoint() - frameGeometry().topLeft();
        event->accept();
        return;
    }
    QMainWindow::mousePressEvent(event);
}

void MainWindow::mouseMoveEvent(QMouseEvent *event) {
    if (m_frameless && m_dragging && (event->buttons() & Qt::LeftButton)) {
        move(event->globalPosition().toPoint() - m_dragOffset);
        event->accept();
        return;
    }
    QMainWindow::mouseMoveEvent(event);
}

void MainWindow::mouseReleaseEvent(QMouseEvent *event) {
    m_dragging = false;
    QMainWindow::mouseReleaseEvent(event);
}

void MainWindow::onForceSyncCache() {
    QString err;
    if (m_bridge->loadWatchlistCategories(true, err)) {
        m_statusLbl->setText(QString("已同步自选 %1 只").arg(m_bridge->watchlistCount()));
        if (m_hud) m_hud->prewarmWatchlist(m_bridge->watchlistKeys());
        if (!m_activeStockKey.isEmpty()) displayCategory(m_bridge->categoryForStock(m_activeStockKey));
    } else {
        m_statusLbl->setText("错误: " + err);
    }
}

void MainWindow::onActiveStockDetected(const QString &stockKey, const QString &stockName) {
    m_activeStockKey = stockKey;
    m_stockTitleLbl->setText(QString("%1 %2").arg(stockName, stockKey.mid(1)));
    if (m_limitUpHud && m_limitUpHudEnabled) {
        m_limitUpHud->setActiveStock(stockKey, stockName);
    }

    if (m_limitUpMode) {
        if (stockKey == m_selfSwitchedKey) m_selfSwitchedKey.clear();
        if (m_hud) {
            HudSnapshot snap;
            snap.stockKey = stockKey;
            snap.stockName = stockName;
            snap.category = m_categoryLbl->text();
            m_hud->setAgentVmIp(m_bridge->vmIp());
            m_hud->updateSnapshot(snap);
            m_hud->requestDeviations({stockKey});
        }
        m_quoteReqToken++;
        m_bridge->fetchQuotes({stockKey}, m_quoteReqToken);
        rebuildLimitUpTable();
        return;
    }

    if (m_lockCategory || !m_followEnabled || stockKey == m_selfSwitchedKey) {
        if (stockKey == m_selfSwitchedKey) m_selfSwitchedKey.clear();
        if (m_hotFallbackActive) {
            if (m_hud) {
                HudSnapshot snap;
                snap.stockKey = stockKey;
                snap.stockName = stockName;
                snap.category = m_categoryLbl->text();
                m_hud->setAgentVmIp(m_bridge->vmIp());
                m_hud->updateSnapshot(snap);
                m_hud->requestDeviations({stockKey});
            }
            m_quoteReqToken++;
            m_bridge->fetchQuotes({stockKey}, m_quoteReqToken);
            rebuildHotFallbackTable();
        } else {
            rebuildPeerTable();
        }
        return;
    }

    // 核心优先级：已在自选股中 → 最高优先级，显示用户手动维护的同类自选分类
    if (m_bridge->isInWatchlist(stockKey)) {
        m_hotFallbackActive = false;
        m_categoryLbl->setStyleSheet("color: #00FFFF; font-size: 12px; font-weight: bold; border: none; background: transparent;");
        displayCategory(m_bridge->categoryForStock(stockKey));
    } else {
        // 非自选股 → 自动无感识别最热最相关板块并展示强势股 Top 15
        showHotSectorFallback(stockKey);
    }
}

void MainWindow::displayCategory(const QString &category) {
    m_hotFallbackActive = false;
    m_curCategory = category;
    QStringList peers = m_bridge->peersInCategory(category);
    if (!m_activeStockKey.isEmpty() && !peers.contains(m_activeStockKey)) {
        peers.prepend(m_activeStockKey);
    }

    m_categoryLbl->setText(QString("[%1]").arg(category));
    m_peerQuotes.clear();
    for (const QString &k : peers) {
        PeerQuote q;
        q.key = k;
        q.name = m_bridge->stockName(k);
        m_peerQuotes[k] = q;
    }
    rebuildPeerTable();

    if (m_hud) {
        m_hud->setAgentVmIp(m_bridge->vmIp());
        m_hud->requestDeviations(peers);
    }

    m_quoteReqToken++;
    m_bridge->fetchQuotes(peers, m_quoteReqToken);
}

static constexpr int kWatchlistBatchToken = -999;

void MainWindow::onRefreshAllWatchlist() {
    const QStringList keys = m_bridge->watchlistKeys();
    if (keys.isEmpty()) return;
    const QTime now = QTime::currentTime();
    const int hm = now.hour() * 100 + now.minute();
    const bool trading = (QDate::currentDate().dayOfWeek() <= 5) && ((hm >= 914 && hm <= 1132) || (hm >= 1259 && hm <= 1505));
    const int targetMs = trading ? 5000 : 60000;
    if (m_watchlistQuoteTimer->interval() != targetMs) {
        m_watchlistQuoteTimer->setInterval(targetMs);
    }
    m_bridge->fetchQuotes(keys, kWatchlistBatchToken);
}

void MainWindow::onRefreshPeers() {
    if (m_limitUpMode || m_hotFallbackActive) {
        if (!m_activeStockKey.isEmpty()) {
            m_quoteReqToken++;
            m_bridge->fetchQuotes({m_activeStockKey}, m_quoteReqToken);
        }
        return;
    }
    if (m_curCategory.isEmpty()) return;
    QStringList peers = m_bridge->peersInCategory(m_curCategory);
    if (!m_activeStockKey.isEmpty() && !peers.contains(m_activeStockKey)) peers.prepend(m_activeStockKey);
    m_quoteReqToken++;
    m_bridge->fetchQuotes(peers, m_quoteReqToken);
}

void MainWindow::onQuotesBatchReady(int requestToken, const QMap<QString, PeerQuote> &quotes) {
    if (requestToken == kWatchlistBatchToken) {
        if (m_hud) {
            m_hud->updateLiveQuotes(quotes);
        }
        if (!m_limitUpMode && !m_hotFallbackActive) {
            bool peerChanged = false;
            for (auto it = quotes.begin(); it != quotes.end(); ++it) {
                if (m_peerQuotes.contains(it.key())) {
                    m_peerQuotes[it.key()] = it.value();
                    peerChanged = true;
                }
            }
            if (peerChanged) rebuildPeerTable();
        }
        return;
    }
    if (requestToken != m_quoteReqToken) return;
    if (m_hud) {
        m_hud->updateLiveQuotes(quotes);
    }
    if (m_limitUpMode || m_hotFallbackActive) return;
    for (auto it = quotes.begin(); it != quotes.end(); ++it) {
        m_peerQuotes[it.key()] = it.value();
    }
    rebuildPeerTable();
}

void MainWindow::rebuildPeerTable() {
    if (m_limitUpMode || m_hotFallbackActive) return;
    QVector<PeerQuote> list;
    list.reserve(m_peerQuotes.size());
    double sumPct = 0.0;
    int upCnt = 0, downCnt = 0, limitUpCnt = 0;

    for (auto it = m_peerQuotes.begin(); it != m_peerQuotes.end(); ++it) {
        list.append(it.value());
        sumPct += it.value().pct;
        if (it.value().pct > 0) upCnt++;
        else if (it.value().pct < 0) downCnt++;
        if (it.value().pct >= 9.8) limitUpCnt++;
    }

    std::sort(list.begin(), list.end(), [](const PeerQuote &a, const PeerQuote &b) {
        return a.pct > b.pct;
    });

    int activeRank = -1;
    for (int i = 0; i < list.size(); ++i) {
        if (list[i].key == m_activeStockKey) { activeRank = i + 1; break; }
    }

    const double avg = list.isEmpty() ? 0.0 : sumPct / list.size();
    const QString avgCol = avg >= 0 ? "#FF3232" : "#00E600";
    const QString rankStr = activeRank > 0 ? QString(" 第%1/%2").arg(activeRank).arg(list.size()) : "";
    m_statLbl->setText(QString("<span style='color:%1'>均%2%3%</span>  板%4  <span style='color:#FF3232'>%5</span>/<span style='color:#00E600'>%6</span>%7")
        .arg(avgCol).arg(avg > 0 ? "+" : "").arg(avg, 0, 'f', 2)
        .arg(limitUpCnt).arg(upCnt).arg(downCnt).arg(rankStr));

    QSignalBlocker blocker(m_peerTable);
    m_peerTable->clearSpans();
    if (m_peerTable->columnCount() != 3) {
        m_peerTable->setColumnCount(3);
        m_peerTable->setHorizontalHeaderLabels({"名称", "涨幅%", "额"});
        m_peerTable->horizontalHeader()->setSectionResizeMode(0, QHeaderView::Stretch);
        m_peerTable->setColumnWidth(1, 52);
        m_peerTable->setColumnWidth(2, 38);
    }
    m_peerTable->setRowCount(list.size());
    int activeRow = -1;

    for (int i = 0; i < list.size(); ++i) {
        const PeerQuote &q = list[i];
        const bool isActive = (q.key == m_activeStockKey);
        if (isActive) activeRow = i;

        // 2C: Peer list severe-deviation badge
        QString displayName = (isActive ? "▸" : "") + q.name;
        QColor nameCol("#FFFF00"); // Classic TDX Yellow stock name
        QString devTip;
        if (m_hud) {
            const DeviationInfo di = m_hud->cachedDeviation(q.key);
            if (di.valid) {
                devTip = QString("偏10: %1%2% | 价100: %3 | 明100: %4 | 偏30: %5%6%")
                    .arg(di.dev10 > 0 ? "+" : "").arg(di.dev10, 0, 'f', 1)
                    .arg(di.price100, 0, 'f', 2)
                    .arg(di.tomorrow100, 0, 'f', 2)
                    .arg(di.dev30 > 0 ? "+" : "").arg(di.dev30, 0, 'f', 1);
                if (di.triggered10 || di.triggered30) {
                    displayName += " [异]";
                    nameCol = QColor("#FF4040");
                } else if (di.tomorrowZtTriggers) {
                    displayName += " [明异]";
                    nameCol = QColor("#FF8C00");
                } else if (di.dev10 >= 70.0) {
                    displayName += QString(" [%1%]").arg(static_cast<int>(di.dev10));
                    nameCol = QColor("#FFD700");
                }
            }
        }

        auto *c0 = new QTableWidgetItem(displayName);
        c0->setData(Qt::UserRole, q.key);
        c0->setForeground(nameCol);
        const QString priceTip = q.price > 0 ? QString("现价: %1").arg(q.price, 0, 'f', q.price < 10 ? 3 : 2) : QString();
        if (!devTip.isEmpty() && !priceTip.isEmpty()) c0->setToolTip(priceTip + "\n" + devTip);
        else if (!devTip.isEmpty()) c0->setToolTip(devTip);
        else if (!priceTip.isEmpty()) c0->setToolTip(priceTip);

        auto *c1 = new QTableWidgetItem(q.price > 0 ? QString("%1%2%").arg(q.pct > 0 ? "+" : "").arg(q.pct, 0, 'f', 2) : "--");
        c1->setTextAlignment(Qt::AlignRight | Qt::AlignVCenter);

        const double amtYi = q.amount / 10000.0;
        QString amtText = "--";
        if (q.amount > 0) {
            if (amtYi >= 100.0) amtText = QString::number(amtYi, 'f', 0);
            else if (amtYi >= 10.0) amtText = QString::number(amtYi, 'f', 1);
            else amtText = QString::number(amtYi, 'f', 2);
        }
        auto *c2 = new QTableWidgetItem(amtText);
        c2->setTextAlignment(Qt::AlignRight | Qt::AlignVCenter);
        c2->setForeground(amtYi >= 10.0 ? QColor("#00FFFF") : QColor("#66B8B8"));
        if (q.amount > 0) {
            c2->setToolTip(QString("成交额: %1 亿").arg(amtYi, 0, 'f', 2));
        }

        // Classic TDX Red / Green / White
        const QColor col = q.pct > 0 ? QColor("#FF3232") : (q.pct < 0 ? QColor("#00E600") : QColor("#FFFFFF"));
        c1->setForeground(col);

        if (isActive) {
            QFont f = c0->font(); f.setBold(true);
            c0->setFont(f);
            c0->setBackground(QColor("#000078"));
            c1->setBackground(QColor("#000078"));
            c2->setBackground(QColor("#000078"));
        } else if (q.pct >= 9.8) {
            QFont f = c1->font(); f.setBold(true);
            c1->setFont(f);
            c1->setBackground(QColor("#550000"));
        }

        m_peerTable->setItem(i, 0, c0);
        m_peerTable->setItem(i, 1, c1);
        m_peerTable->setItem(i, 2, c2);
    }

    if (activeRow >= 0) m_peerTable->selectRow(activeRow);

    if (m_hud) {
        HudSnapshot snap;
        snap.stockKey = m_activeStockKey;
        snap.stockName = m_activeStockKey.isEmpty() ? QString() : m_bridge->stockName(m_activeStockKey);
        snap.category = m_curCategory;
        snap.activeRank = activeRank;
        snap.peerCount = list.size();
        snap.avgPct = avg;
        snap.upCnt = upCnt;
        snap.downCnt = downCnt;
        snap.limitUpCnt = limitUpCnt;
        for (int i = 0; i < qMin(3, list.size()); ++i) snap.topLeaders.append(list[i]);
        if (list.size() > 3) {
            const int lagStart = qMax(3, list.size() - 2);
            for (int i = list.size() - 1; i >= lagStart; --i) snap.bottomLaggards.append(list[i]);
        }
        m_hud->updateSnapshot(snap);
    }
}

void MainWindow::applyLimitUpWidth(bool expand) {
    const QRect g = geometry();
    const int rightEdge = g.right();
    if (expand) {
        if (g.width() < 290) {
            m_savedNormalWidth = g.width();
            const int targetW = 296;
            setGeometry(rightEdge - targetW + 1, g.top(), targetW, g.height());
        }
    } else {
        if (m_savedNormalWidth > 140 && g.width() != m_savedNormalWidth) {
            setGeometry(rightEdge - m_savedNormalWidth + 1, g.top(), m_savedNormalWidth, g.height());
        }
    }
}

void MainWindow::setLimitUpView(const QString &view) {
    m_limitUpPool = view;
    if (view != "plate") m_limitUpPlateFilter.clear();
    m_btnLuPlate->setChecked(view == "plate");
    m_btnLuLbc->setChecked(view == "lbc");
    m_btnLuZb->setChecked(view == "zb");
    m_btnLuDt->setChecked(view == "dt");
    rebuildLimitUpTable();
}

void MainWindow::onToggleLimitUpMode(bool checked) {
    m_limitUpMode = checked;
    m_limitUpBar->setVisible(checked);
    m_reasonBar->setVisible(checked);
    applyLimitUpWidth(checked);
    if (checked) {
        m_peerTable->setColumnCount(4);
        m_limitUpTimer->start();
        m_statusLbl->setText("加载实时涨停池...");
        m_bridge->fetchLimitUpSnapshot();
        rebuildLimitUpTable();
    } else {
        m_limitUpTimer->stop();
        m_peerTable->setColumnCount(3);
        m_peerTable->setHorizontalHeaderLabels({"名称", "涨幅%", "额"});
        m_peerTable->horizontalHeader()->setSectionResizeMode(0, QHeaderView::Stretch);
        m_peerTable->setColumnWidth(1, 52);
        m_peerTable->setColumnWidth(2, 38);
        if (m_hotFallbackActive) {
            rebuildHotFallbackTable();
        } else if (!m_curCategory.isEmpty()) {
            m_categoryLbl->setText(QString("[%1]").arg(m_curCategory));
            rebuildPeerTable();
        } else if (!m_activeStockKey.isEmpty()) {
            displayCategory(m_bridge->categoryForStock(m_activeStockKey));
        }
    }
}

void MainWindow::onLimitUpSnapshotReady(const LimitUpSnapshot &snap) {
    m_limitUpSnap = snap;
    if (m_limitUpHud) {
        m_limitUpHud->setLimitUpSnapshot(snap);
    }
    if (!m_limitUpMode) return;
    rebuildLimitUpTable();
    const QString src = snap.fromHub ? "tdx-hub" : "东财直连";
    const QString t = snap.updatedAt.size() > 8 ? snap.updatedAt.right(8) : snap.updatedAt;
    m_statusLbl->setText(QString("%1 · %2 · ↑↓扫板切图").arg(src, t));
}

void MainWindow::updateLimitUpReasonBar(const QString &stockKey) {
    if (!m_reasonBar || !m_limitUpMode) return;
    const LimitUpItem *found = nullptr;
    QString poolKind = "zt";
    for (const auto &it : m_limitUpSnap.ztList) { if (it.key == stockKey) { found = &it; poolKind = "zt"; break; } }
    if (!found) for (const auto &it : m_limitUpSnap.zbList) { if (it.key == stockKey) { found = &it; poolKind = "zb"; break; } }
    if (!found) for (const auto &it : m_limitUpSnap.dtList) { if (it.key == stockKey) { found = &it; poolKind = "dt"; break; } }

    if (!found) {
        m_reasonBar->setText("<span style='color:#777'>选中涨停股查看主线题材与涨停逻辑 (↑↓扫板)</span>");
        return;
    }

    QString alertHtml;
    if (found->sealAlert == "drop") {
        alertHtml = QString(" <b style='color:#FF5252'>[封↓%1%]</b>").arg(found->fundDeltaPct, 0, 'f', 0);
    } else if (found->sealAlert == "surge") {
        alertHtml = QString(" <b style='color:#00E676'>[封+%1%]</b>").arg(found->fundDeltaPct, 0, 'f', 0);
    }

    if (poolKind == "zt") {
        const QString reasonShort = found->reason.size() > 46 ? found->reason.left(45) + "…" : found->reason;
        m_reasonBar->setText(
            QString("<b style='color:#00FFFF'>[%1]</b> <span style='color:#FFD700'>首%2 换%3% 封%4亿</span>%5<br>"
                    "<span style='color:#D4DCE8'>%6</span>")
                .arg(found->plate.toHtmlEscaped(), found->firstTime.left(5))
                .arg(found->hs, 0, 'f', 1).arg(found->fundYi, 0, 'f', 2)
                .arg(alertHtml, reasonShort.toHtmlEscaped()));
        m_reasonBar->setToolTip(QString("[%1] %2 (%3)\n首封:%4 换手:%5% 封单:%6亿 炸%7次\n%8")
            .arg(found->plate, found->name, found->code, found->firstTime)
            .arg(found->hs, 0, 'f', 1).arg(found->fundYi, 0, 'f', 2).arg(found->zbc).arg(found->reason));
    } else if (poolKind == "zb") {
        m_reasonBar->setText(
            QString("<b style='color:#FF9800'>[炸板·%1]</b> %2 (%3%1) · 炸%4次 · 首封%5")
                .arg(found->plate.toHtmlEscaped(), found->name.toHtmlEscaped())
                .arg(found->pct, 0, 'f', 2).arg(found->zbc).arg(found->firstTime.left(5)));
    } else {
        m_reasonBar->setText(
            QString("<b style='color:#00E676'>[跌停·%1]</b> %2 · 封跌%3亿 · 连跌%4天")
                .arg(found->plate.toHtmlEscaped(), found->name.toHtmlEscaped())
                .arg(found->fundYi, 0, 'f', 2).arg(found->zbc));
    }
}

void MainWindow::rebuildLimitUpTable() {
    if (!m_limitUpMode) return;

    const auto &s = m_limitUpSnap;
    m_btnLuZb->setText(QString("炸%1").arg(s.zbCount));
    m_btnLuDt->setText(QString("跌%1").arg(s.dtCount));

    QString poolTag = "题材";
    if (m_limitUpPool == "lbc") poolTag = "梯队";
    else if (m_limitUpPool == "zb") poolTag = "炸板";
    else if (m_limitUpPool == "dt") poolTag = "跌停";
    if (m_limitUpPool == "plate" && !m_limitUpPlateFilter.isEmpty()) {
        poolTag = m_limitUpPlateFilter.left(6);
    }
    m_categoryLbl->setText(QString("[%1]").arg(poolTag));

    const QString srCol = s.sealRate >= 70.0 ? "#FF3232" : (s.sealRate < 55.0 && s.sealRate > 0 ? "#00E600" : "#FFD700");
    if (s.fromHub) {
        m_statLbl->setText(
            QString("<span style='color:#FF3232'>板%1</span> <span style='color:#FF9800'>炸%2</span> "
                    "<span style='color:#00E600'>跌%3</span> <span style='color:%4'>封%5%</span> 高%6 "
                    "<span style='color:#00FFFF'>%7亿</span>")
                .arg(s.ztCount).arg(s.zbCount).arg(s.dtCount)
                .arg(srCol).arg(s.sealRate, 0, 'f', 0).arg(s.maxLbc).arg(s.totalAmtYi, 0, 'f', 0));
    } else {
        m_statLbl->setText(
            QString("<span style='color:#FF3232'>涨停%1</span>  最高%2板  <span style='color:#888'>东财直连</span>")
                .arg(s.ztCount).arg(s.maxLbc));
    }

    struct DisplayRow {
        bool isGroup = false;
        QString groupTitle;
        LimitUpItem item;
    };
    QVector<DisplayRow> rows;

    if (m_limitUpPool == "zb") {
        m_peerTable->setHorizontalHeaderLabels({"名称", "涨幅%", "额(亿)", "炸次"});
        m_peerTable->setColumnWidth(1, 56);
        m_peerTable->setColumnWidth(2, 52);
        m_peerTable->setColumnWidth(3, 42);
        for (const auto &it : s.zbList) rows.append({false, {}, it});
    } else if (m_limitUpPool == "dt") {
        m_peerTable->setHorizontalHeaderLabels({"名称", "封跌", "额(亿)", "连跌"});
        m_peerTable->setColumnWidth(1, 56);
        m_peerTable->setColumnWidth(2, 52);
        m_peerTable->setColumnWidth(3, 42);
        for (const auto &it : s.dtList) rows.append({false, {}, it});
    } else {
        m_peerTable->setHorizontalHeaderLabels({"名称", "板", "封单", "额(亿)"});
        m_peerTable->setColumnWidth(1, 42);
        m_peerTable->setColumnWidth(2, 58);
        m_peerTable->setColumnWidth(3, 48);

        if (m_limitUpPool == "lbc") {
            QMap<int, QVector<LimitUpItem>> byLbc;
            for (const auto &it : s.ztList) byLbc[it.lbc].append(it);
            QList<int> keys = byLbc.keys();
            std::sort(keys.begin(), keys.end(), std::greater<int>());
            for (int lbc : keys) {
                const auto &arr = byLbc[lbc];
                rows.append({true, QString("▸ %1 (%2)").arg(lbc == 1 ? "首板" : QString("%1连板").arg(lbc)).arg(arr.size()), {}});
                for (const auto &it : arr) rows.append({false, {}, it});
            }
        } else {
            // Group by primary plate (ordered by plate size)
            QMap<QString, QVector<LimitUpItem>> byPlate;
            for (const auto &it : s.ztList) {
                if (!m_limitUpPlateFilter.isEmpty() && it.plate != m_limitUpPlateFilter) continue;
                byPlate[it.plate].append(it);
            }
            QVector<QPair<QString, int>> pOrder;
            for (auto it = byPlate.begin(); it != byPlate.end(); ++it) pOrder.append({it.key(), it.value().size()});
            std::sort(pOrder.begin(), pOrder.end(), [](const auto &a, const auto &b) {
                bool ha = (a.first == "华为概念"), hb = (b.first == "华为概念");
                if (ha != hb) return ha;
                bool oa = a.first.startsWith("其他"), ob = b.first.startsWith("其他");
                if (oa != ob) return !oa;
                if (a.second != b.second) return a.second > b.second;
                return a.first < b.first;
            });
            for (const auto &p : pOrder) {
                const auto &arr = byPlate[p.first];
                rows.append({true, QString("▸ %1 (%2)").arg(p.first).arg(arr.size()), {}});
                for (const auto &it : arr) rows.append({false, {}, it});
            }
        }
    }

    QSignalBlocker blocker(m_peerTable);
    m_peerTable->clearSpans();
    m_peerTable->setRowCount(rows.size());
    int activeRow = -1;

    for (int i = 0; i < rows.size(); ++i) {
        if (rows[i].isGroup) {
            m_peerTable->setSpan(i, 0, 1, 4);
            auto *gItem = new QTableWidgetItem(rows[i].groupTitle);
            gItem->setData(Qt::UserRole, QString()); // empty key => group header
            gItem->setFlags(Qt::ItemIsEnabled);
            gItem->setForeground(QColor("#FFD700"));
            gItem->setBackground(QColor("#24090C"));
            QFont gf = gItem->font();
            gf.setBold(true);
            gf.setPointSize(11);
            gItem->setFont(gf);
            m_peerTable->setItem(i, 0, gItem);
            continue;
        }

        const auto &it = rows[i].item;
        const bool isActive = (it.key == m_activeStockKey);
        if (isActive) activeRow = i;

        QString dispName = (isActive ? "▸" : "") + it.name;
        if (it.code.startsWith("30") || it.code.startsWith("688")) dispName += "²⁰";
        else if (it.code.startsWith("92") || it.code.startsWith("8") || it.code.startsWith("43")) dispName += "³⁰";

        QColor nameCol("#FFFF00");
        if (m_limitUpPool == "plate" || m_limitUpPool == "lbc") {
            if (it.sealAlert == "drop") nameCol = QColor("#FF5252");
            else if (it.lbc >= 3) nameCol = QColor("#FF8A65");
        }
        auto *c0 = new QTableWidgetItem(dispName);
        c0->setData(Qt::UserRole, it.key);
        c0->setForeground(nameCol);

        QString tip = QString("%1 (%2) | 题材: %3\n连板: %4 | 封单: %5亿 | 成交: %6亿 | 换手: %7% | 首封: %8")
            .arg(it.name, it.code, it.plate, it.boardLabel)
            .arg(it.fundYi, 0, 'f', 2).arg(it.amountYi, 0, 'f', 2).arg(it.hs, 0, 'f', 1).arg(it.firstTime);
        if (!it.reason.isEmpty()) tip += "\n原因: " + it.reason;
        c0->setToolTip(tip);

        QTableWidgetItem *c1 = nullptr;
        QTableWidgetItem *c2 = nullptr;
        QTableWidgetItem *c3 = nullptr;

        if (m_limitUpPool == "zb") {
            c1 = new QTableWidgetItem(QString("%1%2%").arg(it.pct > 0 ? "+" : "").arg(it.pct, 0, 'f', 1));
            c1->setForeground(it.pct >= 0 ? QColor("#FF3232") : QColor("#00E600"));
            c2 = new QTableWidgetItem(QString::number(it.amountYi, 'f', it.amountYi >= 10 ? 1 : 2));
            c2->setForeground(QColor("#00FFFF"));
            c3 = new QTableWidgetItem(QString("%1次").arg(it.zbc));
            c3->setForeground(QColor("#FF9800"));
        } else if (m_limitUpPool == "dt") {
            c1 = new QTableWidgetItem(QString("%1亿").arg(it.fundYi, 0, 'f', it.fundYi >= 10 ? 1 : 2));
            c1->setForeground(QColor("#00E600"));
            c2 = new QTableWidgetItem(QString::number(it.amountYi, 'f', it.amountYi >= 10 ? 1 : 2));
            c2->setForeground(QColor("#00FFFF"));
            c3 = new QTableWidgetItem(QString("%1天").arg(it.zbc));
            c3->setForeground(QColor("#00E600"));
        } else {
            const bool isYizi = it.firstTime.startsWith("09:25") && it.zbc == 0;
            const QString bStr = QString("%1B%2").arg(it.lbc).arg(isYizi ? "*" : "");
            c1 = new QTableWidgetItem(bStr);
            c1->setForeground(it.lbc >= 3 ? QColor("#FFFF00") : (it.lbc == 2 ? QColor("#FF9800") : QColor("#D0D0D0")));
            if (it.lbc >= 3) c1->setBackground(QColor("#550000"));

            QString fStr = it.fundYi >= 10.0 ? QString::number(it.fundYi, 'f', 1)
                         : (it.fundYi > 0 ? QString::number(it.fundYi, 'f', 2) : "--");
            if (it.sealAlert == "drop") fStr += "↓";
            else if (it.sealAlert == "surge") fStr += "↑";
            c2 = new QTableWidgetItem(fStr);
            c2->setForeground(it.sealAlert == "drop" ? QColor("#FF5252")
                            : (it.sealAlert == "surge" ? QColor("#00E676") : QColor("#FFD700")));
            if (it.sealAlert == "drop") c2->setBackground(QColor("#5A1A00"));

            c3 = new QTableWidgetItem(it.amountYi > 0 ? QString::number(it.amountYi, 'f', it.amountYi >= 10 ? 1 : 2) : "--");
            c3->setForeground(it.amountYi >= 10.0 ? QColor("#00FFFF") : QColor("#66B8B8"));
        }

        c1->setTextAlignment(Qt::AlignRight | Qt::AlignVCenter);
        c2->setTextAlignment(Qt::AlignRight | Qt::AlignVCenter);
        c3->setTextAlignment(Qt::AlignRight | Qt::AlignVCenter);

        if (isActive) {
            QFont f = c0->font(); f.setBold(true);
            c0->setFont(f);
            c0->setBackground(QColor("#000078"));
            c1->setBackground(QColor("#000078"));
            c2->setBackground(QColor("#000078"));
            c3->setBackground(QColor("#000078"));
        }

        m_peerTable->setItem(i, 0, c0);
        m_peerTable->setItem(i, 1, c1);
        m_peerTable->setItem(i, 2, c2);
        m_peerTable->setItem(i, 3, c3);
    }

    if (activeRow >= 0) m_peerTable->selectRow(activeRow);
    updateLimitUpReasonBar(m_activeStockKey);
}

void MainWindow::switchToPeer(const QString &peerKey) {
    if (peerKey.isEmpty()) return;
    m_selfSwitchedKey = peerKey;
    m_activeStockKey = peerKey;
    QString nm = m_bridge->stockName(peerKey);
    if (nm.isEmpty() && m_limitUpMode) {
        for (const auto &it : m_limitUpSnap.ztList) { if (it.key == peerKey) { nm = it.name; break; } }
        if (nm.isEmpty()) for (const auto &it : m_limitUpSnap.zbList) { if (it.key == peerKey) { nm = it.name; break; } }
        if (nm.isEmpty()) for (const auto &it : m_limitUpSnap.dtList) { if (it.key == peerKey) { nm = it.name; break; } }
    }
    if (nm.isEmpty() && m_hotFallbackActive) {
        for (const auto &it : m_hotPeers) { if (it.key == peerKey) { nm = it.name; break; } }
    }
    m_stockTitleLbl->setText(QString("%1 %2").arg(nm, peerKey.mid(1)));
    m_bridge->switchTdxStock(peerKey);
    if (m_limitUpMode) {
        if (m_hud) {
            HudSnapshot snap;
            snap.stockKey = peerKey;
            snap.stockName = nm;
            snap.category = m_categoryLbl->text();
            m_hud->setAgentVmIp(m_bridge->vmIp());
            m_hud->updateSnapshot(snap);
            m_hud->requestDeviations({peerKey});
        }
        m_quoteReqToken++;
        m_bridge->fetchQuotes({peerKey}, m_quoteReqToken);
        rebuildLimitUpTable();
    } else if (m_hotFallbackActive) {
        if (m_hud) {
            HudSnapshot snap;
            snap.stockKey = peerKey;
            snap.stockName = nm;
            snap.category = m_categoryLbl->text();
            m_hud->setAgentVmIp(m_bridge->vmIp());
            m_hud->updateSnapshot(snap);
            m_hud->requestDeviations({peerKey});
        }
        m_quoteReqToken++;
        m_bridge->fetchQuotes({peerKey}, m_quoteReqToken);
        rebuildHotFallbackTable();
    } else {
        rebuildPeerTable();
    }
}

void MainWindow::onTableContextMenu(const QPoint &pos) {
    int row = m_peerTable->rowAt(pos.y());
    QMenu menu(this);

    if (m_limitUpMode) {
        QAction *aPlate = menu.addAction(QString("按题材分组 (%1)").arg(m_limitUpSnap.ztCount), [this]() {
            m_limitUpPlateFilter.clear(); setLimitUpView("plate");
        });
        aPlate->setCheckable(true); aPlate->setChecked(m_limitUpPool == "plate" && m_limitUpPlateFilter.isEmpty());

        QAction *aLbc = menu.addAction("按连板梯队分组", [this]() { setLimitUpView("lbc"); });
        aLbc->setCheckable(true); aLbc->setChecked(m_limitUpPool == "lbc");

        QAction *aZb = menu.addAction(QString("炸板池 (%1)").arg(m_limitUpSnap.zbCount), [this]() { setLimitUpView("zb"); });
        aZb->setCheckable(true); aZb->setChecked(m_limitUpPool == "zb");

        QAction *aDt = menu.addAction(QString("跌停池 (%1)").arg(m_limitUpSnap.dtCount), [this]() { setLimitUpView("dt"); });
        aDt->setCheckable(true); aDt->setChecked(m_limitUpPool == "dt");

        if (!m_limitUpSnap.topPlates.isEmpty()) {
            QMenu *pm = menu.addMenu("只看单一题材");
            QAction *allAct = pm->addAction("全部题材", [this]() {
                m_limitUpPlateFilter.clear(); setLimitUpView("plate");
            });
            allAct->setCheckable(true); allAct->setChecked(m_limitUpPlateFilter.isEmpty());
            pm->addSeparator();
            const int lim = qMin(15, m_limitUpSnap.topPlates.size());
            for (int i = 0; i < lim; ++i) {
                const QString label = m_limitUpSnap.topPlates[i];
                const int lp = label.lastIndexOf(" (");
                const QString pname = lp > 0 ? label.left(lp) : label;
                QAction *pa = pm->addAction(label, [this, pname]() {
                    m_limitUpPlateFilter = pname; setLimitUpView("plate");
                });
                pa->setCheckable(true); pa->setChecked(m_limitUpPool == "plate" && m_limitUpPlateFilter == pname);
            }
        }
        menu.addAction("立即刷新涨停数据", [this]() { m_bridge->fetchLimitUpSnapshot(); });
        menu.addSeparator();
    } else if (row >= 0) {
        if (auto *it = m_peerTable->item(row, 0)) {
            const QString key = it->data(Qt::UserRole).toString();
            const QString nm = it->text();
            if (!m_bridge->isInWatchlist(key)) {
                QString hotCat;
                if (m_hotFallbackActive && !m_hotBoards.isEmpty() && m_hotBoardIdx >= 0 && m_hotBoardIdx < m_hotBoards.size()) {
                    hotCat = m_hotBoards[m_hotBoardIdx].name;
                }
                const QString defaultLabel = hotCat.isEmpty()
                    ? QString("+ 加入通达信自选 (%1)").arg(nm)
                    : QString("+ 加入自选 [%1] (%2)").arg(hotCat, nm);
                menu.addAction(defaultLabel, [this, key, nm, hotCat]() {
                    addStockToWatchlistWithCategory(key, nm, hotCat);
                });
                QMenu *addToCatMenu = menu.addMenu("加入自选并归入已有分类");
                for (const QString &cat : m_bridge->allCategories()) {
                    addToCatMenu->addAction(cat, [this, key, nm, cat]() {
                        addStockToWatchlistWithCategory(key, nm, cat);
                    });
                }
                if (m_hotFallbackActive && m_hotBoards.size() > 1) {
                    menu.addAction("切换下一个关联热板块", [this]() { cycleHotFallbackBoard(); });
                }
                menu.addSeparator();
            } else {
                QMenu *catMenu = menu.addMenu("调整所属分类");
                const QString curCat = m_bridge->categoryForStock(key);
                for (const QString &cat : m_bridge->allCategories()) {
                    QAction *act = catMenu->addAction(cat);
                    act->setCheckable(true);
                    act->setChecked(cat == curCat);
                    connect(act, &QAction::triggered, this, [this, key, cat]() {
                        m_bridge->setStockCategory(key, cat);
                        displayCategory(m_curCategory);
                    });
                }
                menu.addSeparator();
            }
        }
    }

    menu.addAction(m_frameless ? "恢复窗口边框 (⌘B)" : "无边框嵌入模式 (⌘B)", [this]() {
        m_btnFrameless->setChecked(!m_btnFrameless->isChecked());
    });
    menu.addAction(m_hudEnabled ? "隐藏全屏 HUD (⌘U)" : "显示全屏 HUD (⌘U)", [this]() {
        m_btnHud->setChecked(!m_btnHud->isChecked());
    });
    if (m_hud) {
        menu.addAction(QString("切换 HUD 透明度 [当前:%1] (⌘⇧U)").arg(m_hud->opacityLabel()), [this]() {
            m_hud->cycleOpacity();
            m_statusLbl->setText("HUD 透明度: " + m_hud->opacityLabel());
        });
    }
    menu.addAction(m_alwaysOnTop ? "取消置顶" : "窗口置顶", [this]() {
        m_btnOnTop->setChecked(!m_btnOnTop->isChecked());
    });

    menu.exec(m_peerTable->viewport()->mapToGlobal(pos));
}

bool MainWindow::eventFilter(QObject *obj, QEvent *event) {
    // Click category label in hot-fallback state cycles related hot boards
    if (obj == m_categoryLbl && event->type() == QEvent::MouseButtonPress) {
        if (m_hotFallbackActive && !m_limitUpMode) {
            cycleHotFallbackBoard();
            return true;
        }
    }
    // Double-click header bar toggles Frameless <-> Framed mode
    if (obj == m_headerBar && event->type() == QEvent::MouseButtonDblClick) {
        m_btnFrameless->setChecked(!m_btnFrameless->isChecked());
        return true;
    }
    if (obj == m_peerTable && event->type() == QEvent::KeyPress) {
        auto *ke = static_cast<QKeyEvent *>(event);
        if (ke->key() == Qt::Key_Up || ke->key() == Qt::Key_Down) {
            const int step = (ke->key() == Qt::Key_Down) ? 1 : -1;
            const int cnt = m_peerTable->rowCount();
            int next = m_peerTable->currentRow() + step;
            while (next >= 0 && next < cnt) {
                auto *it = m_peerTable->item(next, 0);
                if (it && !it->data(Qt::UserRole).toString().isEmpty()) {
                    m_peerTable->selectRow(next);
                    switchToPeer(it->data(Qt::UserRole).toString());
                    break;
                }
                next += step;
            }
            return true;
        }
    }
    return QMainWindow::eventFilter(obj, event);
}

// ============================================================================
// 非自选股自动最热相关板块兜底 + 一键加自选 (自选股始终最高优先级)
// ============================================================================

bool MainWindow::isNoiseHotBoard(const QString &name) {
    static const QStringList noise = {
        "融资融券", "深股通", "沪股通", "转融券", "昨日涨停", "昨日连板",
        "昨日触板", "百元股", "亏损股", "微盘股", "ST股", "破净股",
        "高股息", "MSCI", "富时", "标普", "证金", "社保", "基金重仓",
        "机构重仓", "QFII", "AH股", "板块", "低价股", "预盈预增",
        "预亏预减", "送转", "次新", "含可转债", "深成", "中证",
        "创业板综", "上证", "深证", "标准普尔", "注册制", "股权激励",
        "参股", "回购", "增持", "举牌", "独角兽", "专精特新"
    };
    for (const QString &kw : noise) {
        if (name.contains(kw, Qt::CaseInsensitive)) return true;
    }
    return false;
}

QString MainWindow::codeToTdxKey(const QString &code) {
    if (code.startsWith('6')) return "1" + code;
    if (code.startsWith('4') || code.startsWith('8') || code.startsWith('9')) return "2" + code;
    return "0" + code;
}

void MainWindow::showHotSectorFallback(const QString &stockKey) {
    if (stockKey.size() != 7) return;
    m_hotFallbackActive = true;
    m_hotSourceKey = stockKey;
    m_categoryLbl->setStyleSheet("color: #FFA726; font-size: 12px; font-weight: bold; border: none; background: transparent;");

    if (m_hud) {
        HudSnapshot snap;
        snap.stockKey = stockKey;
        snap.stockName = m_bridge->stockName(stockKey);
        snap.category = "热板块识别中";
        m_hud->setAgentVmIp(m_bridge->vmIp());
        m_hud->updateSnapshot(snap);
        m_hud->requestDeviations({stockKey});
    }

    if (m_hotBoardsCache.contains(stockKey) && !m_hotBoardsCache[stockKey].isEmpty()) {
        m_hotBoards = m_hotBoardsCache[stockKey];
        m_hotBoardIdx = 0;
        fetchHotPeersForBoard(m_hotBoards[0]);
        return;
    }

    const int seq = ++m_hotReqSeq;
    const QString code = stockKey.mid(1);
    const QString secPrefix = (stockKey.startsWith('1') || code.startsWith('6')) ? "1" : "0";
    m_categoryLbl->setText("[热·识别中]");
    m_statusLbl->setText("非自选 · 正在识别最热板块...");

    const QString urlStr = QString("https://push2.eastmoney.com/api/qt/slist/get"
                                   "?fltt=2&invt=2&fields=f12,f14,f3&secid=%1.%2&spt=3&pi=0&po=1&np=1&pz=60")
                               .arg(secPrefix, code);
    QNetworkRequest req{QUrl(urlStr)};
    req.setRawHeader("User-Agent", "Mozilla/5.0");
    req.setTransferTimeout(7000);

    QNetworkReply *reply = m_hotNam->get(req);
    connect(reply, &QNetworkReply::finished, this, [this, reply, stockKey, seq]() {
        reply->deleteLater();
        if (seq != m_hotReqSeq || !m_hotFallbackActive || m_limitUpMode) return;

        if (reply->error() != QNetworkReply::NoError) {
            m_statusLbl->setText("热板块识别失败，回退自选分类");
            m_hotFallbackActive = false;
            displayCategory(m_bridge->categoryForStock(stockKey));
            return;
        }

        QJsonDocument doc = QJsonDocument::fromJson(reply->readAll());
        QJsonArray diff = doc.object().value("data").toObject().value("diff").toArray();

        QVector<HotBoardInfo> filtered, fallback;
        for (const QJsonValue &v : diff) {
            QJsonObject o = v.toObject();
            QString bc = o.value("f12").toString();
            QString bn = o.value("f14").toString();
            double bp = o.value("f3").toDouble(0.0);
            if (bc.isEmpty() || bn.isEmpty()) continue;
            HotBoardInfo info{bc, bn, bp};
            fallback.append(info);
            if (!isNoiseHotBoard(bn)) filtered.append(info);
        }
        if (filtered.isEmpty()) filtered = fallback;
        if (filtered.isEmpty()) {
            m_hotFallbackActive = false;
            displayCategory(m_bridge->categoryForStock(stockKey));
            return;
        }

        std::sort(filtered.begin(), filtered.end(), [](const HotBoardInfo &a, const HotBoardInfo &b) {
            return a.pct > b.pct;
        });
        if (filtered.size() > 6) filtered.resize(6);

        m_hotBoardsCache[stockKey] = filtered;
        m_hotBoards = filtered;
        m_hotBoardIdx = 0;
        fetchHotPeersForBoard(m_hotBoards[0]);
    });
}

void MainWindow::cycleHotFallbackBoard() {
    if (!m_hotFallbackActive || m_hotBoards.size() <= 1) return;
    m_hotBoardIdx = (m_hotBoardIdx + 1) % m_hotBoards.size();
    fetchHotPeersForBoard(m_hotBoards[m_hotBoardIdx]);
}

void MainWindow::fetchHotPeersForBoard(const HotBoardInfo &board) {
    const int seq = ++m_hotReqSeq;
    m_categoryLbl->setText(QString("[热·%1]").arg(board.name));
    m_statusLbl->setText(QString("非自选 · %1 (%2%3%) · ⌘D加自选")
                             .arg(board.name, board.pct >= 0 ? "+" : "")
                             .arg(board.pct, 0, 'f', 1));

    const QString urlStr = QString("https://push2.eastmoney.com/api/qt/clist/get"
                                   "?pn=1&pz=20&po=1&np=1&fltt=2&invt=2&fid=f3&fs=b:%1"
                                   "&fields=f12,f14,f2,f3,f6,f109")
                               .arg(board.code);
    QNetworkRequest req{QUrl(urlStr)};
    req.setRawHeader("User-Agent", "Mozilla/5.0");
    req.setTransferTimeout(7000);

    QNetworkReply *reply = m_hotNam->get(req);
    connect(reply, &QNetworkReply::finished, this, [this, reply, board, seq]() {
        reply->deleteLater();
        if (seq != m_hotReqSeq || !m_hotFallbackActive || m_limitUpMode) return;
        if (reply->error() != QNetworkReply::NoError) return;

        QJsonDocument doc = QJsonDocument::fromJson(reply->readAll());
        QJsonArray diff = doc.object().value("data").toObject().value("diff").toArray();

        m_hotPeers.clear();
        for (const QJsonValue &v : diff) {
            QJsonObject o = v.toObject();
            QString code = o.value("f12").toString();
            QString name = o.value("f14").toString();
            if (code.isEmpty() || !o.value("f2").isDouble()) continue;
            double price = o.value("f2").toDouble(0.0);
            double amt = o.value("f6").toDouble(0.0);
            if (price <= 0.0 || amt <= 0.0) continue;

            HotPeerItem it;
            it.code = code;
            it.key = codeToTdxKey(code);
            it.name = name;
            it.price = price;
            it.pct = o.value("f3").toDouble(0.0);
            it.pct5d = o.value("f109").toDouble(0.0);
            it.amtYi = amt / 1e8;
            m_hotPeers.append(it);
            if (m_hotPeers.size() >= 15) break;
        }
        rebuildHotFallbackTable();
    });
}

void MainWindow::rebuildHotFallbackTable() {
    if (!m_hotFallbackActive || m_limitUpMode) return;

    m_peerTable->setColumnCount(3);
    m_peerTable->setHorizontalHeaderLabels({"名称", "涨幅%", "额"});
    m_peerTable->horizontalHeader()->setSectionResizeMode(0, QHeaderView::Stretch);
    m_peerTable->setColumnWidth(1, 52);
    m_peerTable->setColumnWidth(2, 38);

    int upCnt = 0, downCnt = 0, ztCnt = 0;
    double sumPct = 0.0;
    for (const auto &it : m_hotPeers) {
        sumPct += it.pct;
        if (it.pct > 0) upCnt++;
        else if (it.pct < 0) downCnt++;
        if (it.pct >= 9.8) ztCnt++;
    }
    const double avg = m_hotPeers.isEmpty() ? 0.0 : (sumPct / m_hotPeers.size());
    m_statLbl->setText(QString("热板均%1%2%  涨%3/跌%4%5")
                           .arg(avg >= 0 ? "+" : "")
                           .arg(avg, 0, 'f', 2)
                           .arg(upCnt)
                           .arg(downCnt)
                           .arg(ztCnt > 0 ? QString("  板%1").arg(ztCnt) : ""));

    m_peerTable->setRowCount(m_hotPeers.size());
    int activeRow = -1;
    for (int i = 0; i < m_hotPeers.size(); ++i) {
        const auto &it = m_hotPeers[i];
        const bool isActive = (it.key == m_activeStockKey);
        if (isActive) activeRow = i;

        QColor pctColor(200, 200, 200);
        if (it.pct > 0.001) pctColor = QColor(255, 68, 68);
        else if (it.pct < -0.001) pctColor = QColor(0, 230, 118);

        const bool inZxg = m_bridge->isInWatchlist(it.key);
        auto *c0 = new QTableWidgetItem(inZxg ? ("★" + it.name) : it.name);
        c0->setData(Qt::UserRole, it.key);
        c0->setForeground(isActive ? QColor(0, 255, 255) : QColor(255, 255, 0));
        c0->setToolTip(QString("%1 (%2) %3\n现价:%4 今日:%5% 5日:%6% 额:%7亿\n右键可一键加入通达信自选")
                           .arg(it.name, it.code, inZxg ? "[已在自选]" : "[未在自选]")
                           .arg(it.price, 0, 'f', 2)
                           .arg(it.pct, 0, 'f', 2)
                           .arg(it.pct5d, 0, 'f', 2)
                           .arg(it.amtYi, 0, 'f', 2));

        auto *c1 = new QTableWidgetItem(QString("%1%2%").arg(it.pct >= 0 ? "+" : "").arg(it.pct, 0, 'f', 1));
        c1->setTextAlignment(Qt::AlignRight | Qt::AlignVCenter);
        c1->setForeground(pctColor);

        auto *c2 = new QTableWidgetItem(QString::number(it.amtYi, 'f', 1));
        c2->setTextAlignment(Qt::AlignRight | Qt::AlignVCenter);
        c2->setForeground(QColor(0, 220, 220));

        if (isActive) {
            const QBrush bg(QColor(26, 53, 85));
            c0->setBackground(bg);
            c1->setBackground(bg);
            c2->setBackground(bg);
        }

        m_peerTable->setItem(i, 0, c0);
        m_peerTable->setItem(i, 1, c1);
        m_peerTable->setItem(i, 2, c2);
    }

    if (activeRow >= 0) {
        m_peerTable->blockSignals(true);
        m_peerTable->selectRow(activeRow);
        m_peerTable->blockSignals(false);
    }
}

void MainWindow::addStockToWatchlistWithCategory(const QString &stockKey, const QString &stockName, const QString &category) {
    QString err;
    if (!m_bridge->addToWatchlist(stockKey, stockName, category, err)) {
        m_statusLbl->setText("加自选失败: " + err);
        return;
    }
    const QString finalCat = m_bridge->categoryForStock(stockKey);
    m_hotFallbackActive = false;
    m_categoryLbl->setStyleSheet("color: #00FFFF; font-size: 12px; font-weight: bold; border: none; background: transparent;");
    displayCategory(finalCat);
    m_statusLbl->setText(QString("已加自选 %1 -> [%2] (共%3只)")
                             .arg(stockName.isEmpty() ? stockKey.mid(1) : stockName, finalCat)
                             .arg(m_bridge->watchlistCount()));
}

void MainWindow::showCapsuleMenu(const QPoint &globalPos) {
    QMenu menu(this);
    menu.setStyleSheet(R"(
        QMenu {
            background-color: #0D0D10;
            color: #E0E4EC;
            border: 1px solid #800000;
            padding: 4px 0px;
            font-size: 12px;
        }
        QMenu::item {
            padding: 5px 16px;
        }
        QMenu::item:selected {
            background-color: #6E0000;
            color: #FFFF00;
        }
        QMenu::separator {
            height: 1px;
            background: #331010;
            margin: 3px 8px;
        }
    )");

    const QString curName = m_activeStockKey.isEmpty()
        ? QString()
        : (m_bridge->stockName(m_activeStockKey).isEmpty() ? m_activeStockKey.mid(1) : m_bridge->stockName(m_activeStockKey));

    // 0. 同板块涨停复盘 HUD 悬浮卡开关
    if (m_limitUpHud) {
        menu.addAction(m_limitUpHudEnabled ? "隐藏同板块涨停 HUD" : "显示同板块涨停 HUD", [this, curName]() {
            m_limitUpHudEnabled = !m_limitUpHudEnabled;
            if (m_limitUpHudEnabled) {
                if (m_limitUpSnap.ztList.isEmpty()) {
                    m_bridge->fetchLimitUpSnapshot();
                }
                if (!m_activeStockKey.isEmpty()) {
                    m_limitUpHud->setActiveStock(m_activeStockKey, curName);
                }
            }
            syncVisibilityWithTdxForeground();
        });
    }

    // 1. 实时涨停 / 连板梯队抽屉
    const bool luShowing = m_drawerOpen && isVisible() && m_limitUpMode;
    menu.addAction(luShowing ? "收起实时涨停榜" : "实时涨停 / 连板梯队", [this, luShowing]() {
        if (luShowing) {
            m_drawerOpen = false;
            hide();
            return;
        }
        setWindowTitle("实时涨停榜");
        m_drawerOpen = true;
        if (!m_limitUpMode && m_btnLimitUp) m_btnLimitUp->setChecked(true);
        show();
        raise();
        syncVisibilityWithTdxForeground();
    });

    menu.addSeparator();

    // 3. 当前股一键加入通达信自选
    if (!m_activeStockKey.isEmpty() && !m_bridge->isInWatchlist(m_activeStockKey)) {
        menu.addAction(QString("+ 加入通达信自选 (%1)").arg(curName), [this, curName]() {
            QString cat;
            if (m_hotFallbackActive && !m_hotBoards.isEmpty() && m_hotBoardIdx >= 0 && m_hotBoardIdx < m_hotBoards.size()) {
                cat = m_hotBoards[m_hotBoardIdx].name;
            }
            addStockToWatchlistWithCategory(m_activeStockKey, curName, cat);
        });
    }

    // 4. 同步通达信自选与数据
    menu.addAction("同步通达信自选 (zxg.blk)", [this]() {
        onForceSyncCache();
    });

    menu.addSeparator();

    // 5. 胶囊透明度 & 退出
    if (m_hud) {
        menu.addAction(QString("切换透明度 [%1]").arg(m_hud->opacityLabel()), [this]() {
            m_hud->cycleOpacity();
            if (m_limitUpHud) m_limitUpHud->setHudOpacity(m_hud->hudOpacity());
        });
    }
    menu.addAction("退出伴侣", [this]() {
        m_quitting = true;
        if (m_hud) {
            m_hud->close();
            m_hud->deleteLater();
            m_hud = nullptr;
        }
        if (m_limitUpHud) {
            m_limitUpHud->close();
            m_limitUpHud->deleteLater();
            m_limitUpHud = nullptr;
        }
        if (m_floatBtn) {
            m_floatBtn->close();
            m_floatBtn->deleteLater();
            m_floatBtn = nullptr;
        }
        QApplication::quit();
    });

    // Pop menu upward above the bottom-right button (clamped to screen)
    const QSize sz = menu.sizeHint();
    const QRect avail = QGuiApplication::primaryScreen()->availableGeometry();
    int px = globalPos.x() + 32 - sz.width();
    int py = globalPos.y() - sz.height() - 4;
    if (px < avail.left() + 4) px = avail.left() + 4;
    if (px + sz.width() > avail.right() - 4) px = avail.right() - sz.width() - 4;
    if (py < avail.top() + 4) py = globalPos.y() + 36;
    menu.exec(QPoint(px, py));
}
