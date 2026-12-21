#include "limituphudpanel.h"

#include <QApplication>
#include <QClipboard>
#include <QDateTime>
#include <QGuiApplication>
#include <QHeaderView>
#include <QJsonArray>
#include <QJsonDocument>
#include <QJsonObject>
#include <QMenu>
#include <QMouseEvent>
#include <QNetworkReply>
#include <QNetworkRequest>
#include <QPainter>
#include <QScreen>
#include <QSettings>
#include <QUrl>
#include <algorithm>
#include <memory>

namespace {
constexpr int kPanelWidth = 348;
constexpr int kCollapsedHeight = 30;
constexpr int kMaxExpandedHeight = 356;
constexpr qint64 kCacheTtlMs = 10 * 60 * 1000;
} // namespace

LimitUpHudPanel::LimitUpHudPanel(HudOverlay *devHud, QWidget *parent)
    : QWidget(parent), m_devHud(devHud), m_nam(new QNetworkAccessManager(this)) {
    setWindowFlags(Qt::Window
                   | Qt::FramelessWindowHint
                   | Qt::WindowStaysOnTopHint
                   | Qt::WindowDoesNotAcceptFocus);
    setAttribute(Qt::WA_TranslucentBackground, true);
    setAttribute(Qt::WA_ShowWithoutActivating, true);
    setFocusPolicy(Qt::NoFocus);

    setupUi();

    QSettings st("qiudao", "tdx-companion");
    m_collapsed = st.value("limitUpHud/collapsed", false).toBool();

    const QRect avail = QGuiApplication::primaryScreen()->availableGeometry();
    const int defX = avail.left() + 12;
    const int defY = avail.top() + 108; // right below the 228x34 deviation card at (12, 68)
    int px = st.value("limitUpHud/x", defX).toInt();
    int py = st.value("limitUpHud/y", defY).toInt();
    px = qBound(avail.left(), px, avail.right() - kPanelWidth);
    py = qBound(avail.top(), py, avail.bottom() - 80);
    move(px, py);
    resize(kPanelWidth, 240);
    applyCollapsedState();
}

void LimitUpHudPanel::setupUi() {
    auto *root = new QVBoxLayout(this);
    root->setContentsMargins(6, 5, 6, 6);
    root->setSpacing(4);

    // Header row: Sector tabs + Lock / Date / Collapse / Close
    m_headerWidget = new QWidget(this);
    m_headerWidget->setCursor(Qt::OpenHandCursor);
    auto *hdrRow = new QHBoxLayout(m_headerWidget);
    hdrRow->setContentsMargins(0, 0, 0, 0);
    hdrRow->setSpacing(4);

    auto *tabContainer = new QWidget(m_headerWidget);
    m_tabLayout = new QHBoxLayout(tabContainer);
    m_tabLayout->setContentsMargins(0, 0, 0, 0);
    m_tabLayout->setSpacing(3);
    hdrRow->addWidget(tabContainer, 1);

    auto mkMiniBtn = [&](const QString &txt, const QString &tip, bool checkable) {
        auto *b = new QPushButton(txt, m_headerWidget);
        b->setCheckable(checkable);
        b->setFocusPolicy(Qt::NoFocus);
        b->setCursor(Qt::PointingHandCursor);
        b->setToolTip(tip);
        b->setFixedHeight(20);
        b->setStyleSheet(R"(
            QPushButton {
                background: rgba(34, 38, 48, 200);
                color: #B8C2D4;
                border: 1px solid rgba(120, 130, 150, 70);
                border-radius: 4px;
                padding: 0px 5px;
                font-size: 10px;
                font-weight: 600;
            }
            QPushButton:hover { border-color: #D9534F; color: #FFFFFF; }
            QPushButton:checked { background: #7A1414; color: #FFD700; border-color: #CC3333; }
        )");
        return b;
    };

    m_btnLock = mkMiniBtn("锁", "锁定当前板块列表，点击个股翻图时不跳走", true);
    connect(m_btnLock, &QPushButton::toggled, this, [this](bool on) {
        m_locked = on;
        m_btnLock->setText(on ? "已锁" : "锁");
    });

    m_btnDate = mkMiniBtn("今日▾", "切换复盘日期（支持近5个交易日回看）", false);
    connect(m_btnDate, &QPushButton::clicked, this, &LimitUpHudPanel::showDateMenu);

    m_btnCollapse = mkMiniBtn("─", "折叠/展开同板块涨停卡片", false);
    m_btnCollapse->setFixedWidth(20);
    connect(m_btnCollapse, &QPushButton::clicked, this, [this]() {
        m_collapsed = !m_collapsed;
        QSettings("qiudao", "tdx-companion").setValue("limitUpHud/collapsed", m_collapsed);
        applyCollapsedState();
    });

    m_btnClose = mkMiniBtn("×", "隐藏同板块涨停卡片（可从右下角菜单重新打开）", false);
    m_btnClose->setFixedWidth(20);
    connect(m_btnClose, &QPushButton::clicked, this, &LimitUpHudPanel::hideRequested);

    hdrRow->addWidget(m_btnLock);
    hdrRow->addWidget(m_btnDate);
    hdrRow->addWidget(m_btnCollapse);
    hdrRow->addWidget(m_btnClose);
    root->addWidget(m_headerWidget);

    // Summary line (Sector Verdict: max height / seal rate / 20cm / big-volume core)
    m_summaryLbl = new QLabel("等待通达信选股 & 涨停池数据...", this);
    m_summaryLbl->setStyleSheet(R"(
        QLabel {
            color: #C8D2E2;
            background: rgba(24, 28, 38, 175);
            border: 1px solid rgba(110, 40, 40, 90);
            border-radius: 4px;
            padding: 3px 6px;
            font-size: 11px;
            font-family: "PingFang SC", "Menlo", sans-serif;
        }
    )");
    root->addWidget(m_summaryLbl);

    // Compact dark table (4 cols: 板 | 名称(含角色+异动点) | 首封/涨 | 封单/成交)
    m_table = new QTableWidget(0, 4, this);
    m_table->setFocusPolicy(Qt::NoFocus);
    m_table->setEditTriggers(QAbstractItemView::NoEditTriggers);
    m_table->setSelectionMode(QAbstractItemView::SingleSelection);
    m_table->setSelectionBehavior(QAbstractItemView::SelectRows);
    m_table->setShowGrid(false);
    m_table->verticalHeader()->setVisible(false);
    m_table->verticalHeader()->setDefaultSectionSize(22);
    m_table->horizontalHeader()->setVisible(true);
    m_table->horizontalHeader()->setHighlightSections(false);
    m_table->setHorizontalScrollBarPolicy(Qt::ScrollBarAlwaysOff);
    m_table->setVerticalScrollMode(QAbstractItemView::ScrollPerPixel);
    m_table->setContextMenuPolicy(Qt::CustomContextMenu);
    m_table->setHorizontalHeaderLabels({"板/态", "同板块涨停股", "首封/幅", "封单/成交"});

    auto *hh = m_table->horizontalHeader();
    hh->setSectionResizeMode(0, QHeaderView::Fixed);
    hh->setSectionResizeMode(1, QHeaderView::Stretch);
    hh->setSectionResizeMode(2, QHeaderView::Fixed);
    hh->setSectionResizeMode(3, QHeaderView::Fixed);
    m_table->setColumnWidth(0, 48);
    m_table->setColumnWidth(2, 56);
    m_table->setColumnWidth(3, 86);

    m_table->setStyleSheet(R"(
        QTableWidget {
            background: transparent;
            color: #E2E8F0;
            border: none;
            font-size: 11.5px;
            font-family: "PingFang SC", "Menlo", monospace;
            selection-background-color: rgba(120, 20, 20, 150);
            selection-color: #00FFFF;
        }
        QHeaderView::section {
            background: rgba(20, 22, 28, 190);
            color: #8A96A8;
            border: none;
            border-bottom: 1px solid rgba(110, 35, 35, 110);
            padding: 2px 4px;
            font-size: 10px;
            font-weight: 600;
        }
        QTableWidget::item {
            padding: 0px 4px;
            border-bottom: 1px solid rgba(255, 255, 255, 14);
        }
        QScrollBar:vertical {
            background: transparent;
            width: 5px;
        }
        QScrollBar::handle:vertical {
            background: rgba(160, 60, 60, 140);
            border-radius: 2px;
            min-height: 20px;
        }
        QScrollBar::add-line:vertical, QScrollBar::sub-line:vertical { height: 0px; }
    )");

    connect(m_table, &QTableWidget::cellClicked, this, [this](int row, int) {
        auto *item = m_table->item(row, 1);
        if (!item) return;
        const QString key = item->data(Qt::UserRole).toString();
        if (key.size() != 7) return;
        // Keep the current sector tab steady when stepping through stocks inside the HUD
        m_internalClickPending = true;
        m_activeStockKey = key;
        rebuildTable();
        emit stockClicked(key);
    });
    connect(m_table, &QTableWidget::customContextMenuRequested, this, &LimitUpHudPanel::onTableContextMenu);

    root->addWidget(m_table, 1);
}

void LimitUpHudPanel::paintEvent(QPaintEvent *) {
    QPainter p(this);
    p.setRenderHint(QPainter::Antialiasing, true);
    const int alpha = qBound(155, static_cast<int>(232 * m_opacity), 242);
    QRectF r = QRectF(rect()).adjusted(0.5, 0.5, -0.5, -0.5);
    p.setBrush(QColor(11, 13, 18, alpha));
    p.setPen(QPen(QColor(135, 32, 32, 185), 1.0));
    p.drawRoundedRect(r, 6, 6);
}

void LimitUpHudPanel::mousePressEvent(QMouseEvent *event) {
    if (event->button() == Qt::LeftButton && event->position().y() <= 34) {
        m_dragging = true;
        m_dragOffset = event->globalPosition().toPoint() - frameGeometry().topLeft();
        m_headerWidget->setCursor(Qt::ClosedHandCursor);
        event->accept();
        return;
    }
    QWidget::mousePressEvent(event);
}

void LimitUpHudPanel::mouseMoveEvent(QMouseEvent *event) {
    if (m_dragging) {
        move(event->globalPosition().toPoint() - m_dragOffset);
        event->accept();
        return;
    }
    QWidget::mouseMoveEvent(event);
}

void LimitUpHudPanel::mouseReleaseEvent(QMouseEvent *event) {
    if (m_dragging) {
        m_dragging = false;
        m_headerWidget->setCursor(Qt::OpenHandCursor);
        QSettings st("qiudao", "tdx-companion");
        st.setValue("limitUpHud/x", x());
        st.setValue("limitUpHud/y", y());
        event->accept();
        return;
    }
    QWidget::mouseReleaseEvent(event);
}

void LimitUpHudPanel::setHudOpacity(double opacity) {
    m_opacity = qBound(0.65, opacity, 1.0);
    update();
}

void LimitUpHudPanel::setAlwaysOnTop(bool onTop) {
    const bool wasVisible = isVisible();
    Qt::WindowFlags f = Qt::Window
                        | Qt::FramelessWindowHint
                        | Qt::WindowDoesNotAcceptFocus;
    if (onTop) f |= Qt::WindowStaysOnTopHint;
    setWindowFlags(f);
    setAttribute(Qt::WA_TranslucentBackground, true);
    setAttribute(Qt::WA_ShowWithoutActivating, true);
    if (wasVisible) show();
}

void LimitUpHudPanel::applyCollapsedState() {
    m_summaryLbl->setVisible(!m_collapsed);
    m_table->setVisible(!m_collapsed);
    m_btnCollapse->setText(m_collapsed ? "+" : "─");
    if (m_collapsed) {
        setFixedSize(kPanelWidth, kCollapsedHeight);
    } else {
        setMinimumSize(kPanelWidth, 130);
        setMaximumSize(kPanelWidth, kMaxExpandedHeight);
        const int rows = m_table->rowCount();
        const int h = qBound(135, 78 + rows * 22 + 8, kMaxExpandedHeight);
        resize(kPanelWidth, h);
    }
}

void LimitUpHudPanel::setLimitUpSnapshot(const LimitUpSnapshot &snap) {
    m_snap = snap;
    rebuildIndex();

    if (!snap.tradeDate.isEmpty() && snap.tradeDate.size() == 8) {
        const QString md = snap.tradeDate.mid(4, 2) + "/" + snap.tradeDate.mid(6, 2);
        m_btnDate->setText((m_selectedDate.isEmpty() ? md : md) + "▾");
    }

    resolveActiveStockSectors();
}

void LimitUpHudPanel::rebuildIndex() {
    m_ztByCode.clear();
    m_zbByCode.clear();
    m_ztByPlate.clear();
    m_zbByPlate.clear();

    for (const auto &it : m_snap.ztList) {
        m_ztByCode[it.code] = it;
        if (!it.plate.isEmpty() && it.plate != "其他") {
            m_ztByPlate[it.plate].append(it);
        }
        for (const QString &op : it.otherPlates) {
            if (!op.isEmpty() && op != "其他") {
                m_ztByPlate[op].append(it);
            }
        }
    }
    for (const auto &it : m_snap.zbList) {
        m_zbByCode[it.code] = it;
        if (!it.plate.isEmpty() && it.plate != "其他") {
            m_zbByPlate[it.plate].append(it);
        }
    }
}

void LimitUpHudPanel::setActiveStock(const QString &stockKey, const QString &stockName) {
    if (stockKey.size() != 7) return;
    const bool changed = (stockKey != m_activeStockKey);
    m_activeStockKey = stockKey;
    if (!stockName.isEmpty()) m_activeStockName = stockName;

    if (!changed) {
        rebuildTable();
        return;
    }

    // If user clicked a row inside the HUD (or locked sector contains this stock), keep tabs stable!
    const bool stayInTab = m_internalClickPending || m_locked;
    m_internalClickPending = false;
    if (stayInTab && !m_tabs.isEmpty() && m_activeTabIdx >= 0 && m_activeTabIdx < m_tabs.size()) {
        const QString code = stockKey.mid(1);
        const auto &cur = m_tabs[m_activeTabIdx];
        bool inCurrent = false;
        for (const auto &it : cur.ztItems) { if (it.code == code) { inCurrent = true; break; } }
        if (!inCurrent) {
            for (const auto &it : cur.zbItems) { if (it.code == code) { inCurrent = true; break; } }
        }
        if (inCurrent || m_locked) {
            rebuildTable();
            return;
        }
    }

    resolveActiveStockSectors();
}

void LimitUpHudPanel::refreshDeviationBadges() {
    if (!m_collapsed && m_table->rowCount() > 0) {
        rebuildTable();
    }
}

bool LimitUpHudPanel::isNoiseBoardName(const QString &name) {
    static const QStringList noise = {
        "融资融券", "深股通", "沪股通", "转融券", "昨日涨停", "昨日连板",
        "昨日触板", "昨日首板", "百元股", "亏损股", "微盘股", "ST股", "破净股",
        "高股息", "MSCI", "富时", "标普", "证金", "社保", "基金重仓",
        "机构重仓", "QFII", "AH股", "低价股", "预盈预增", "预亏预减",
        "送转", "次新", "含可转债", "深成", "中证", "创业板综", "上证",
        "深证", "标准普尔", "注册制", "股权激励", "参股", "回购", "增持",
        "举牌", "独角兽", "专精特新", "国企改革", "央企改革", "沪企",
        "深企", "地方国资", "破发", "超跌", "活跃股", "龙虎榜", "新股"
    };
    for (const QString &kw : noise) {
        if (name.contains(kw, Qt::CaseInsensitive)) return true;
    }
    return false;
}

QString LimitUpHudPanel::toEastmoneySecid(const QString &stockKey) {
    if (stockKey.size() != 7) return {};
    const QChar m = stockKey[0];
    const QString c = stockKey.mid(1);
    return (m == '1' ? "1." : "0.") + c;
}

bool LimitUpHudPanel::is20cmCode(const QString &code) {
    return code.startsWith("30") || code.startsWith("68");
}

void LimitUpHudPanel::sortSectorItems(QVector<LimitUpItem> &items) {
    std::sort(items.begin(), items.end(), [](const LimitUpItem &a, const LimitUpItem &b) {
        if (a.lbc != b.lbc) return a.lbc > b.lbc;
        // For same board height, prioritize one-word / strong seal or big-volume core (>=15亿)
        const bool aCore = a.amountYi >= 15.0;
        const bool bCore = b.amountYi >= 15.0;
        if (aCore != bCore) return aCore;
        if (a.fundYi != b.fundYi) return a.fundYi > b.fundYi;
        return a.amountYi > b.amountYi;
    });
}

void LimitUpHudPanel::resolveActiveStockSectors() {
    if (m_snap.ztList.isEmpty()) {
        m_tabs.clear();
        m_summaryLbl->setText("正在加载今日涨停池...");
        rebuildTabBar();
        rebuildTable();
        return;
    }

    const int seq = ++m_reqSeq;

    // Immediately show fast layer (exact hub plates if active stock is in ZT/ZB, or market fallback)
    if (m_activeStockKey.size() == 7) {
        const qint64 nowMs = QDateTime::currentMSecsSinceEpoch();
        if (m_stockBoardsCache.contains(m_activeStockKey) &&
            (nowMs - m_stockBoardsCache[m_activeStockKey].fetchedMs) < kCacheTtlMs) {
            fetchEmMembersForBoards(m_activeStockKey, m_stockBoardsCache[m_activeStockKey].boards, seq);
        } else {
            // Paint instant hub/industry match first so UI feels 0ms responsive
            finalizeSectorTabs(m_activeStockKey, {});
            fetchEmBoardsForStock(m_activeStockKey, seq);
        }
    } else {
        finalizeSectorTabs(QString(), {});
    }
}

void LimitUpHudPanel::fetchEmBoardsForStock(const QString &stockKey, int reqSeq) {
    const QString secid = toEastmoneySecid(stockKey);
    if (secid.isEmpty()) return;

    const QString url = QString(
        "https://push2.eastmoney.com/api/qt/slist/get"
        "?fltt=2&invt=2&fields=f12,f14,f3&secid=%1&spt=3&pi=0&po=1&np=1&pz=80").arg(secid);
    QNetworkRequest req{QUrl(url)};
    req.setRawHeader("User-Agent", "Mozilla/5.0");
    req.setRawHeader("Referer", "https://quote.eastmoney.com/");
    req.setTransferTimeout(5000);

    QNetworkReply *reply = m_nam->get(req);
    connect(reply, &QNetworkReply::finished, this, [this, reply, stockKey, reqSeq]() {
        const QByteArray raw = reply->readAll();
        reply->deleteLater();
        if (reqSeq != m_reqSeq || stockKey != m_activeStockKey) return;

        QVector<EmBoardDef> boards;
        const QJsonDocument doc = QJsonDocument::fromJson(raw);
        const QJsonArray diff = doc.object().value("data").toObject().value("diff").toArray();
        for (const QJsonValue &v : diff) {
            const QJsonObject o = v.toObject();
            const QString bc = o.value("f12").toString();
            const QString bn = o.value("f14").toString().trimmed();
            if (bc.isEmpty() || bn.isEmpty() || isNoiseBoardName(bn)) continue;
            boards.append({bc, bn, o.value("f3").toDouble(0.0)});
        }
        std::sort(boards.begin(), boards.end(), [](const EmBoardDef &a, const EmBoardDef &b) {
            return a.pct > b.pct;
        });
        if (boards.size() > 6) boards.resize(6);

        m_stockBoardsCache[stockKey] = {QDateTime::currentMSecsSinceEpoch(), boards};
        fetchEmMembersForBoards(stockKey, boards, reqSeq);
    });
}

void LimitUpHudPanel::fetchEmMembersForBoards(const QString &stockKey, const QVector<EmBoardDef> &boards, int reqSeq) {
    if (boards.isEmpty()) {
        finalizeSectorTabs(stockKey, boards);
        return;
    }

    const qint64 nowMs = QDateTime::currentMSecsSinceEpoch();
    QVector<EmBoardDef> toFetch;
    for (const auto &b : boards) {
        if (!m_boardMembersCache.contains(b.code) ||
            (nowMs - m_boardMembersCache[b.code].fetchedMs) >= kCacheTtlMs) {
            toFetch.append(b);
        }
    }
    if (toFetch.isEmpty()) {
        finalizeSectorTabs(stockKey, boards);
        return;
    }

    auto remaining = std::make_shared<int>(toFetch.size());
    for (const auto &b : toFetch) {
        const QString url = QString(
            "https://push2.eastmoney.com/api/qt/clist/get"
            "?pn=1&pz=200&po=1&np=1&fltt=2&invt=2&fid=f3&fs=b:%1&fields=f12").arg(b.code);
        QNetworkRequest req{QUrl(url)};
        req.setRawHeader("User-Agent", "Mozilla/5.0");
        req.setRawHeader("Referer", "https://quote.eastmoney.com/");
        req.setTransferTimeout(5000);

        QNetworkReply *reply = m_nam->get(req);
        connect(reply, &QNetworkReply::finished, this, [this, reply, b, stockKey, boards, reqSeq, remaining]() {
            const QByteArray raw = reply->readAll();
            reply->deleteLater();
            QSet<QString> codes;
            const QJsonDocument doc = QJsonDocument::fromJson(raw);
            const QJsonArray diff = doc.object().value("data").toObject().value("diff").toArray();
            for (const QJsonValue &v : diff) {
                const QString c = v.toObject().value("f12").toString();
                if (!c.isEmpty()) codes.insert(c);
            }
            if (!codes.isEmpty()) {
                m_boardMembersCache[b.code] = {QDateTime::currentMSecsSinceEpoch(), codes};
            }
            (*remaining)--;
            if (*remaining <= 0 && reqSeq == m_reqSeq && stockKey == m_activeStockKey) {
                finalizeSectorTabs(stockKey, boards);
            }
        });
    }
}

void LimitUpHudPanel::finalizeSectorTabs(const QString &stockKey, const QVector<EmBoardDef> &boards) {
    QVector<SectorTabData> tabs;
    QSet<QString> seenNames;

    auto computeTabStats = [](SectorTabData &td) {
        sortSectorItems(td.ztItems);
        std::sort(td.zbItems.begin(), td.zbItems.end(), [](const LimitUpItem &a, const LimitUpItem &b) {
            return a.amountYi > b.amountYi;
        });
        for (const auto &it : td.ztItems) {
            if (it.lbc > td.maxLbc) {
                td.maxLbc = it.lbc;
                td.topLbcName = it.name;
            }
            if (is20cmCode(it.code)) td.count20cm++;
            if (it.amountYi > td.topAmtYi) {
                td.topAmtYi = it.amountYi;
                td.topAmtName = it.name;
            }
        }
    };

    const QString curCode = stockKey.size() == 7 ? stockKey.mid(1) : QString();

    // 1. Direct match from LimitUpSnapshot plates (xgb / Eastmoney industry) if current stock is in ZT/ZB
    auto addDirectPlate = [&](const QString &plate) {
        if (plate.isEmpty() || plate == "其他" || seenNames.contains(plate)) return;
        const auto zts = m_ztByPlate.value(plate);
        const auto zbs = m_zbByPlate.value(plate);
        if (zts.isEmpty() && zbs.isEmpty()) return;
        SectorTabData td;
        td.key = "plate:" + plate;
        td.title = plate;
        td.ztItems = zts;
        td.zbItems = zbs;
        computeTabStats(td);
        seenNames.insert(plate);
        tabs.append(td);
    };

    if (!curCode.isEmpty()) {
        if (m_ztByCode.contains(curCode)) {
            const auto &self = m_ztByCode[curCode];
            addDirectPlate(self.plate);
            for (const QString &op : self.otherPlates) addDirectPlate(op);
        } else if (m_zbByCode.contains(curCode)) {
            addDirectPlate(m_zbByCode[curCode].plate);
        }
    }

    // 2. Precise Eastmoney concept/industry constituent intersection with today's ZT & ZB pools
    for (const auto &b : boards) {
        if (seenNames.contains(b.name)) continue;
        if (!m_boardMembersCache.contains(b.code)) continue;
        const QSet<QString> &members = m_boardMembersCache[b.code].codes;

        SectorTabData td;
        td.key = "em:" + b.code;
        td.title = b.name;
        td.boardPct = b.pct;
        td.hasBoardPct = true;

        for (const QString &c : members) {
            if (m_ztByCode.contains(c)) td.ztItems.append(m_ztByCode[c]);
            else if (m_zbByCode.contains(c)) td.zbItems.append(m_zbByCode[c]);
        }
        if (td.ztItems.isEmpty() && td.zbItems.isEmpty()) continue;
        computeTabStats(td);
        seenNames.insert(b.name);
        tabs.append(td);
    }

    // Sort matched sector tabs: more limit-ups first, then higher maxLbc, then stronger boardPct
    std::sort(tabs.begin(), tabs.end(), [](const SectorTabData &a, const SectorTabData &b) {
        if (a.ztItems.size() != b.ztItems.size()) return a.ztItems.size() > b.ztItems.size();
        if (a.maxLbc != b.maxLbc) return a.maxLbc > b.maxLbc;
        return a.boardPct > b.boardPct;
    });
    if (tabs.size() > 3) tabs.resize(3);

    // 3. Always include a "全市场" fallback tab (today's highest ladder & top volume)
    SectorTabData allTab;
    allTab.key = "__ALL__";
    allTab.title = "全市场";
    allTab.ztItems = m_snap.ztList;
    allTab.zbItems = m_snap.zbList;
    computeTabStats(allTab);
    if (allTab.ztItems.size() > 30) allTab.ztItems.resize(30);
    if (allTab.zbItems.size() > 6) allTab.zbItems.resize(6);
    tabs.append(allTab);

    m_tabs = tabs;
    m_activeTabIdx = 0;

    rebuildTabBar();
    rebuildTable();
}

void LimitUpHudPanel::rebuildTabBar() {
    while (QLayoutItem *child = m_tabLayout->takeAt(0)) {
        if (child->widget()) child->widget()->deleteLater();
        delete child;
    }

    for (int i = 0; i < m_tabs.size(); ++i) {
        const auto &td = m_tabs[i];
        QString shortName = td.title.left(5);
        const QString lbl = QString("%1 %2").arg(shortName).arg(td.ztItems.size());
        auto *btn = new QPushButton(lbl, m_headerWidget);
        btn->setFocusPolicy(Qt::NoFocus);
        btn->setCursor(Qt::PointingHandCursor);
        btn->setFixedHeight(20);
        btn->setToolTip(QString("%1：涨停 %2 只 / 炸板 %3 只%4")
                            .arg(td.title)
                            .arg(td.ztItems.size())
                            .arg(td.zbItems.size())
                            .arg(td.hasBoardPct ? QString(" (板块 %1%2%)").arg(td.boardPct >= 0 ? "+" : "").arg(td.boardPct, 0, 'f', 2) : QString()));
        const bool active = (i == m_activeTabIdx);
        btn->setStyleSheet(active
            ? "QPushButton { background:#7A1414; color:#FFD700; border:1px solid #CC3333; border-radius:4px; padding:0 6px; font-size:10.5px; font-weight:700; }"
            : "QPushButton { background:rgba(28,32,42,190); color:#9AA7BA; border:1px solid rgba(100,110,130,60); border-radius:4px; padding:0 5px; font-size:10px; font-weight:600; }"
              "QPushButton:hover { color:#FFFFFF; border-color:#884444; }");
        connect(btn, &QPushButton::clicked, this, [this, i]() {
            m_activeTabIdx = i;
            rebuildTabBar();
            rebuildTable();
        });
        m_tabLayout->addWidget(btn);
    }
    m_tabLayout->addStretch(1);
}

void LimitUpHudPanel::rebuildTable() {
    m_table->setRowCount(0);
    if (m_tabs.isEmpty() || m_activeTabIdx < 0 || m_activeTabIdx >= m_tabs.size()) {
        applyCollapsedState();
        return;
    }

    const auto &td = m_tabs[m_activeTabIdx];
    const int ztN = td.ztItems.size();
    const int zbN = td.zbItems.size();
    const double sealPct = (ztN + zbN) > 0 ? (ztN * 100.0 / (ztN + zbN)) : 0.0;

    // Build crisp 1-line sector verdict
    QStringList parts;
    if (td.key == "__ALL__") {
        const QString nm = m_activeStockName.isEmpty() ? m_activeStockKey.mid(1) : m_activeStockName;
        if (!nm.isEmpty()) parts << QString("%1 暂无同板涨停 · 全市场%2板").arg(nm).arg(m_snap.ztCount);
        else parts << QString("全市场 涨停%1 / 炸%2").arg(m_snap.ztCount).arg(m_snap.zbCount);
    } else {
        if (td.maxLbc > 0) parts << QString("高%1板(%2)").arg(td.maxLbc).arg(td.topLbcName);
        parts << QString("封%1%").arg(sealPct, 0, 'f', 0);
        if (td.count20cm > 0) parts << QString("20cm %1只").arg(td.count20cm);
        if (td.topAmtYi >= 12.0) parts << QString("军:%1 %2亿").arg(td.topAmtName).arg(td.topAmtYi, 0, 'f', 0);
    }
    m_summaryLbl->setText(parts.join(" · "));

    const QString curCode = m_activeStockKey.size() == 7 ? m_activeStockKey.mid(1) : QString();

    auto appendRow = [&](const LimitUpItem &it, bool isBroken) {
        const int r = m_table->rowCount();
        m_table->insertRow(r);

        const bool isSelf = (!curCode.isEmpty() && it.code == curCode);
        const bool is20 = is20cmCode(it.code);
        const bool isBigCore = (it.amountYi >= 15.0);
        const bool isHigh = (!isBroken && td.maxLbc >= 2 && it.lbc == td.maxLbc);

        // Col 0: Board height or broken tag
        QString bTxt = isBroken ? QString("炸%1").arg(qMax(1, it.zbc))
                                : (it.boardLabel.isEmpty() ? (it.lbc >= 2 ? QString("%1板").arg(it.lbc) : "首板") : it.boardLabel);
        auto *c0 = new QTableWidgetItem(bTxt);
        c0->setTextAlignment(Qt::AlignCenter);
        if (isBroken) c0->setForeground(QColor(180, 130, 75));
        else if (it.lbc >= 3) c0->setForeground(QColor(255, 65, 65));
        else if (it.lbc == 2) c0->setForeground(QColor(255, 165, 50));
        else c0->setForeground(QColor(225, 200, 120));

        // Col 1: Role tag + Stock name + Deviation warning dot
        QString rolePrefix;
        if (isBroken && isBigCore) rolePrefix = "[雷]";
        else if (isHigh) rolePrefix = "[高]";
        else if (isBigCore) rolePrefix = "[军]";
        else if (is20) rolePrefix = "[20]";

        QString devMark;
        QString devTip;
        if (m_devHud) {
            const DeviationInfo d = m_devHud->cachedDeviation(it.key);
            if (d.valid) {
                devTip = QString("\n严重异动：10日偏离 %1% (触发价 %2)%3")
                             .arg(d.dev10, 0, 'f', 1)
                             .arg(d.price100, 0, 'f', 2)
                             .arg(d.triggered10 ? " [已触发!]" : (d.tomorrowZtTriggers ? " [明板触发!]" : ""));
                if (d.triggered10) devMark = " ●";
                else if (d.dev10 >= 90.0 || d.tomorrowZtTriggers) devMark = " ▲";
            }
        }

        const QString nameTxt = rolePrefix + it.name + devMark;
        auto *c1 = new QTableWidgetItem(nameTxt);
        c1->setData(Qt::UserRole, it.key);
        c1->setData(Qt::UserRole + 1, it.name);
        if (isSelf) {
            c1->setForeground(QColor(0, 255, 255));
            QFont bf = c1->font();
            bf.setBold(true);
            c1->setFont(bf);
        } else if (isBroken) {
            c1->setForeground(QColor(170, 175, 185));
        } else if (isHigh) {
            c1->setForeground(QColor(255, 225, 90));
        } else if (is20) {
            c1->setForeground(QColor(215, 165, 255));
        } else if (isBigCore) {
            c1->setForeground(QColor(125, 225, 255));
        } else {
            c1->setForeground(QColor(232, 236, 244));
        }

        // Col 2: First seal time (or pct for broken)
        QString tTxt;
        if (isBroken) {
            tTxt = QString("%1%2%").arg(it.pct >= 0 ? "+" : "").arg(it.pct, 0, 'f', 1);
        } else {
            const QString hm = it.firstTime.size() >= 5 ? it.firstTime.left(5) : it.firstTime;
            if (it.zbc == 0 && hm <= "09:26" && !hm.isEmpty() && hm != "--") tTxt = "一字";
            else tTxt = hm;
        }
        auto *c2 = new QTableWidgetItem(tTxt);
        c2->setTextAlignment(Qt::AlignCenter);
        if (isBroken) c2->setForeground(it.pct >= 0 ? QColor(235, 115, 95) : QColor(70, 210, 110));
        else if (tTxt == "一字") c2->setForeground(QColor(255, 85, 85));
        else c2->setForeground(QColor(165, 178, 198));

        // Col 3: Seal fund / Turnover
        QString mTxt;
        if (isBroken) {
            mTxt = QString("成%1亿").arg(it.amountYi, 0, 'f', 1);
        } else if (it.amountYi >= 15.0) {
            mTxt = QString("成%1/封%2").arg(it.amountYi, 0, 'f', 0).arg(it.fundYi, 0, 'f', 1);
        } else {
            mTxt = QString("封%1/成%2").arg(it.fundYi, 0, 'f', 1).arg(it.amountYi, 0, 'f', 1);
        }
        auto *c3 = new QTableWidgetItem(mTxt);
        c3->setTextAlignment(Qt::AlignRight | Qt::AlignVCenter);
        c3->setForeground(isBroken ? QColor(180, 140, 100) : QColor(200, 208, 222));

        // Rich hover tooltip (shows full limit-up reason without cluttering compact HUD)
        const QString tip = QString("%1 (%2) · %3\n成交 %4亿 | 封单 %5亿 | 换手 %6% | 首封 %7 | 炸%8次\n逻辑：%9%10")
                                .arg(it.name, it.code, bTxt)
                                .arg(it.amountYi, 0, 'f', 2)
                                .arg(it.fundYi, 0, 'f', 2)
                                .arg(it.hs, 0, 'f', 1)
                                .arg(it.firstTime.isEmpty() ? "--" : it.firstTime)
                                .arg(it.zbc)
                                .arg(it.reason.isEmpty() ? it.plate : it.reason)
                                .arg(devTip);
        for (auto *cell : {c0, c1, c2, c3}) {
            cell->setToolTip(tip);
            if (isSelf) cell->setBackground(QColor(0, 75, 90, 130));
            else if (isBroken) cell->setBackground(QColor(48, 32, 18, 95));
        }

        m_table->setItem(r, 0, c0);
        m_table->setItem(r, 1, c1);
        m_table->setItem(r, 2, c2);
        m_table->setItem(r, 3, c3);
    };

    const int maxZt = qMin(20, td.ztItems.size());
    for (int i = 0; i < maxZt; ++i) appendRow(td.ztItems[i], false);
    const int maxZb = qMin(5, td.zbItems.size());
    for (int i = 0; i < maxZb; ++i) appendRow(td.zbItems[i], true);

    // Request background severe-deviation calculation for high-board peers
    if (m_devHud) {
        QStringList highKeys;
        for (int i = 0; i < maxZt; ++i) {
            if (td.ztItems[i].lbc >= 2) highKeys.append(td.ztItems[i].key);
        }
        if (!highKeys.isEmpty()) m_devHud->requestDeviations(highKeys);
    }

    applyCollapsedState();
}

void LimitUpHudPanel::showDateMenu() {
    QMenu menu(this);
    menu.setStyleSheet(R"(
        QMenu { background:#0D0F14; color:#E0E4EC; border:1px solid #800000; padding:3px 0; font-size:11.5px; }
        QMenu::item { padding:4px 14px; }
        QMenu::item:selected { background:#6E0000; color:#FFFF00; }
    )");

    menu.addAction("最新 / 实时涨停池", [this]() {
        m_selectedDate.clear();
        m_btnDate->setText("今日▾");
        emit dateChanged(QString());
    });
    menu.addSeparator();

    QDate d = QDate::currentDate();
    int added = 0;
    while (added < 6) {
        if (d.dayOfWeek() <= 5) {
            const QString ymd = d.toString("yyyyMMdd");
            const QString lbl = d.toString("yyyy-MM-dd (ddd)");
            menu.addAction(lbl, [this, ymd]() {
                m_selectedDate = ymd;
                m_btnDate->setText(ymd.mid(4, 2) + "/" + ymd.mid(6, 2) + "▾");
                emit dateChanged(ymd);
            });
            added++;
        }
        d = d.addDays(-1);
    }

    menu.exec(m_btnDate->mapToGlobal(QPoint(0, m_btnDate->height() + 2)));
}

void LimitUpHudPanel::onTableContextMenu(const QPoint &pos) {
    const int row = m_table->rowAt(pos.y());
    if (row < 0) return;
    auto *item = m_table->item(row, 1);
    if (!item) return;
    const QString key = item->data(Qt::UserRole).toString();
    const QString name = item->data(Qt::UserRole + 1).toString();
    const QString plate = (m_activeTabIdx >= 0 && m_activeTabIdx < m_tabs.size() && m_tabs[m_activeTabIdx].key != "__ALL__")
                              ? m_tabs[m_activeTabIdx].title : QString();

    QMenu menu(this);
    menu.setStyleSheet(R"(
        QMenu { background:#0D0F14; color:#E0E4EC; border:1px solid #800000; padding:3px 0; font-size:11.5px; }
        QMenu::item { padding:4px 14px; }
        QMenu::item:selected { background:#6E0000; color:#FFFF00; }
    )");

    menu.addAction(QString("切到通达信 (%1)").arg(name), [this, key]() {
        m_internalClickPending = true;
        emit stockClicked(key);
    });
    menu.addAction(QString("+ 加入自选 [%1]").arg(plate.isEmpty() ? "涨停复盘" : plate), [this, key, name, plate]() {
        emit addToWatchlistRequested(key, name, plate.isEmpty() ? QStringLiteral("涨停复盘") : plate);
    });
    menu.addAction("复制代码 " + key.mid(1), [key]() {
        QApplication::clipboard()->setText(key.mid(1));
    });
    menu.addSeparator();
    menu.addAction("立即刷新涨停池", [this]() {
        emit refreshRequested();
    });

    menu.exec(m_table->viewport()->mapToGlobal(pos));
}
