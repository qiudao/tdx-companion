#include "TradeWindow.h"

#include <QApplication>
#include <QComboBox>
#include <QDateTime>
#include <QDialog>
#include <QDialogButtonBox>
#include <QDir>
#include <QFileInfo>
#include <QFormLayout>
#include <QFrame>
#include <QGridLayout>
#include <QHBoxLayout>
#include <QJsonArray>
#include <QJsonDocument>
#include <QMessageBox>
#include <QShortcut>
#include <QVBoxLayout>

static QString findBackendBinary() {
    const QString home = QDir::homePath();
    const QStringList candidates = {
        home + "/.local/bin/tdx-trade",
        home + "/work/tdx_qt/tdx-companion/tools/tdx-trade/tdx-trade",
        "/usr/local/bin/tdx-trade",
    };
    for (const QString &p : candidates) {
        if (QFileInfo::exists(p) && QFileInfo(p).isExecutable()) {
            return p;
        }
    }
    return "tdx-trade";
}

TradeWindow::TradeWindow(QWidget *parent) : QMainWindow(parent) {
    setWindowTitle("TDX Trade — 多账户极速操盘台");
    resize(780, 680);
    setMinimumSize(700, 600);

    quoteDebounce_ = new QTimer(this);
    quoteDebounce_->setSingleShot(true);
    quoteDebounce_->setInterval(400);
    connect(quoteDebounce_, &QTimer::timeout, this, &TradeWindow::onQueryQuote);

    setupUi();
    applyDarkTheme();
    startBackend();

    // Shortcuts
    auto *scBuy = new QShortcut(QKeySequence("Ctrl+Return"), this);
    connect(scBuy, &QShortcut::activated, this, &TradeWindow::onBuyClicked);
    auto *scRefresh = new QShortcut(QKeySequence("Ctrl+R"), this);
    connect(scRefresh, &QShortcut::activated, this, &TradeWindow::onDoctorClicked);
}

TradeWindow::~TradeWindow() {
    if (proc_) {
        proc_->closeWriteChannel();
        if (!proc_->waitForFinished(800)) {
            proc_->kill();
        }
    }
}

void TradeWindow::setupUi() {
    auto *central = new QWidget(this);
    setCentralWidget(central);
    auto *root = new QVBoxLayout(central);
    root->setContentsMargins(16, 14, 16, 14);
    root->setSpacing(12);

    // 1. Top Status & Toolbar Card
    auto *topCard = new QFrame;
    topCard->setObjectName("card");
    auto *topLay = new QVBoxLayout(topCard);
    topLay->setContentsMargins(14, 10, 14, 10);
    topLay->setSpacing(8);

    auto *statusRow = new QHBoxLayout;
    connBadge_ = new QLabel("● 连接中...");
    connBadge_->setObjectName("badgeWarn");
    gtjaBadge_ = new QLabel("国泰海通: 待检测");
    gtjaBadge_->setObjectName("badgeMuted");
    gsBadge_ = new QLabel("国盛睿: 待检测");
    gsBadge_->setObjectName("badgeMuted");
    busyLabel_ = new QLabel("");
    busyLabel_->setObjectName("busyLbl");

    statusRow->addWidget(connBadge_);
    statusRow->addWidget(gtjaBadge_);
    statusRow->addWidget(gsBadge_);
    statusRow->addStretch();
    statusRow->addWidget(busyLabel_);
    topLay->addLayout(statusRow);

    auto *toolRow = new QHBoxLayout;
    toolRow->setSpacing(8);
    auto *btnReady = new QPushButton("⚡ 一键全部就绪");
    btnReady->setObjectName("readyBtn");
    btnReady->setCursor(Qt::PointingHandCursor);
    toolRow->addWidget(btnReady);

    auto *btnDoctor = new QPushButton("体检 (⌘R)");
    auto *btnLogin = new QPushButton("一键登录");
    auto *btnTile = new QPushButton("左右分屏");
    auto *btnFunds = new QPushButton("刷新资金");
    auto *btnSettings = new QPushButton("密码 / 自动登录");
    for (auto *b : {btnDoctor, btnLogin, btnTile, btnFunds, btnSettings}) {
        b->setObjectName("toolBtn");
        b->setCursor(Qt::PointingHandCursor);
        toolRow->addWidget(b);
    }
    toolRow->addStretch();
    topLay->addLayout(toolRow);
    root->addWidget(topCard);

    connect(btnReady, &QPushButton::clicked, this, [this]() {
        setBusy(true, "正在拉起登录并分屏置顶全部券商...");
        sendRpc({{"op", "ready"}});
    });
    connect(btnDoctor, &QPushButton::clicked, this, &TradeWindow::onDoctorClicked);
    connect(btnLogin, &QPushButton::clicked, this, &TradeWindow::onLoginClicked);
    connect(btnTile, &QPushButton::clicked, this, &TradeWindow::onTileClicked);
    connect(btnFunds, &QPushButton::clicked, this, &TradeWindow::onFundsClicked);
    connect(btnSettings, &QPushButton::clicked, this, &TradeWindow::onSettingsClicked);

    // 2. Order Entry Card
    auto *orderCard = new QFrame;
    orderCard->setObjectName("card");
    auto *orderLay = new QVBoxLayout(orderCard);
    orderLay->setContentsMargins(16, 14, 16, 14);
    orderLay->setSpacing(12);

    // Row A: Symbol input + real-time quote strip
    auto *symRow = new QHBoxLayout;
    symRow->setSpacing(10);
    auto *symLbl = new QLabel("标的");
    symLbl->setFixedWidth(44);
    symbolEdit_ = new QLineEdit;
    symbolEdit_->setPlaceholderText("输入代码 / 中文名 / 拼音 (如 601988, 中国银行, zgyh)");
    symbolEdit_->setFixedWidth(280);
    auto *btnQuote = new QPushButton("查价");
    btnQuote->setObjectName("toolBtn");
    btnQuote->setCursor(Qt::PointingHandCursor);

    quoteTitleLbl_ = new QLabel("—");
    quoteTitleLbl_->setObjectName("quoteTitle");
    quoteNowLbl_ = new QLabel("现价: —");
    quoteUpLbl_ = new QLabel("涨停: —");
    quoteUpLbl_->setStyleSheet("color:#f87171; font-weight:600;");
    quoteDownLbl_ = new QLabel("跌停: —");
    quoteDownLbl_->setStyleSheet("color:#4ade80; font-weight:600;");

    symRow->addWidget(symLbl);
    symRow->addWidget(symbolEdit_);
    symRow->addWidget(btnQuote);
    symRow->addSpacing(8);
    symRow->addWidget(quoteTitleLbl_);
    symRow->addWidget(quoteNowLbl_);
    symRow->addWidget(quoteUpLbl_);
    symRow->addWidget(quoteDownLbl_);
    symRow->addStretch();
    orderLay->addLayout(symRow);

    connect(symbolEdit_, &QLineEdit::returnPressed, this, &TradeWindow::onQueryQuote);
    connect(symbolEdit_, &QLineEdit::textChanged, this, [this](const QString &t) {
        if (t.trimmed().length() >= 2) {
            quoteDebounce_->start();
        }
    });
    connect(btnQuote, &QPushButton::clicked, this, &TradeWindow::onQueryQuote);

    // Row B: Price input + quick price buttons
    auto *priceRow = new QHBoxLayout;
    priceRow->setSpacing(8);
    auto *priceLbl = new QLabel("价格");
    priceLbl->setFixedWidth(44);
    priceSpin_ = new QDoubleSpinBox;
    priceSpin_->setDecimals(2);
    priceSpin_->setRange(0.01, 9999.99);
    priceSpin_->setSingleStep(0.01);
    priceSpin_->setFixedWidth(130);

    auto *btnUp = new QPushButton("涨停价");
    btnUp->setObjectName("upBtn");
    auto *btnNow = new QPushButton("现价");
    btnNow->setObjectName("toolBtn");
    auto *btnDown = new QPushButton("跌停价");
    btnDown->setObjectName("downBtn");
    for (auto *b : {btnUp, btnNow, btnDown}) {
        b->setCursor(Qt::PointingHandCursor);
    }

    priceRow->addWidget(priceLbl);
    priceRow->addWidget(priceSpin_);
    priceRow->addWidget(btnUp);
    priceRow->addWidget(btnNow);
    priceRow->addWidget(btnDown);
    priceRow->addStretch();
    orderLay->addLayout(priceRow);

    connect(btnUp, &QPushButton::clicked, this, [this]() {
        if (curLimitUp_ > 0) priceSpin_->setValue(curLimitUp_);
        else onQueryQuote();
    });
    connect(btnNow, &QPushButton::clicked, this, [this]() {
        if (curNow_ > 0) priceSpin_->setValue(curNow_);
        else onQueryQuote();
    });
    connect(btnDown, &QPushButton::clicked, this, [this]() {
        if (curLimitDown_ > 0) priceSpin_->setValue(curLimitDown_);
        else onQueryQuote();
    });
    connect(priceSpin_, QOverload<double>::of(&QDoubleSpinBox::valueChanged), this, &TradeWindow::updateEstAmount);

    // Row C: Qty input + quick qty buttons + est amount
    auto *qtyRow = new QHBoxLayout;
    qtyRow->setSpacing(8);
    auto *qtyLbl = new QLabel("股数");
    qtyLbl->setFixedWidth(44);
    qtySpin_ = new QSpinBox;
    qtySpin_->setRange(100, 1000000);
    qtySpin_->setSingleStep(100);
    qtySpin_->setValue(100);
    qtySpin_->setFixedWidth(130);

    qtyRow->addWidget(qtyLbl);
    qtyRow->addWidget(qtySpin_);
    for (int q : {100, 500, 1000, 2000, 5000}) {
        auto *qb = new QPushButton(QString::number(q));
        qb->setObjectName("qtyBtn");
        qb->setCursor(Qt::PointingHandCursor);
        connect(qb, &QPushButton::clicked, this, [this, q]() { qtySpin_->setValue(q); });
        qtyRow->addWidget(qb);
    }
    estAmountLbl_ = new QLabel("预估金额: ¥0.00");
    estAmountLbl_->setObjectName("estLbl");
    qtyRow->addSpacing(10);
    qtyRow->addWidget(estAmountLbl_);
    qtyRow->addStretch();
    orderLay->addLayout(qtyRow);

    connect(qtySpin_, QOverload<int>::of(&QSpinBox::valueChanged), this, &TradeWindow::updateEstAmount);

    // Row D: Account selection & flags
    auto *optRow = new QHBoxLayout;
    optRow->setSpacing(16);
    auto *accLbl = new QLabel("账户");
    accLbl->setFixedWidth(44);
    chkGtja_ = new QCheckBox("国泰海通 (两融)");
    chkGtja_->setChecked(true);
    chkGs_ = new QCheckBox("国盛睿");
    chkGs_->setChecked(true);
    chkPrefill_ = new QCheckBox("仅填单(不提交)");
    chkNoDialog_ = new QCheckBox("无弹窗极速");

    optRow->addWidget(accLbl);
    optRow->addWidget(chkGtja_);
    optRow->addWidget(chkGs_);
    optRow->addSpacing(20);
    optRow->addWidget(chkPrefill_);
    optRow->addWidget(chkNoDialog_);
    optRow->addStretch();
    orderLay->addLayout(optRow);

    // Row E: Primary Buy / Sell buttons
    auto *actRow = new QHBoxLayout;
    actRow->setSpacing(12);
    buyBtn_ = new QPushButton("买入  (⌘⏎)");
    buyBtn_->setObjectName("buyBtn");
    buyBtn_->setMinimumHeight(46);
    buyBtn_->setCursor(Qt::PointingHandCursor);

    sellBtn_ = new QPushButton("卖出");
    sellBtn_->setObjectName("sellBtn");
    sellBtn_->setMinimumHeight(46);
    sellBtn_->setCursor(Qt::PointingHandCursor);

    actRow->addWidget(buyBtn_, 3);
    actRow->addWidget(sellBtn_, 2);
    orderLay->addLayout(actRow);

    connect(buyBtn_, &QPushButton::clicked, this, &TradeWindow::onBuyClicked);
    connect(sellBtn_, &QPushButton::clicked, this, &TradeWindow::onSellClicked);

    // Row F: Quick Cancel Strip
    auto *canRow = new QHBoxLayout;
    canRow->setSpacing(10);
    cancelAllBtn_ = new QPushButton("双账户一键全撤");
    cancelAllBtn_->setObjectName("cancelBtn");
    cancelAllBtn_->setMinimumHeight(36);
    cancelGtjaBtn_ = new QPushButton("只撤国泰海通");
    cancelGtjaBtn_->setObjectName("toolBtn");
    cancelGtjaBtn_->setMinimumHeight(36);
    cancelGsBtn_ = new QPushButton("只撤国盛睿");
    cancelGsBtn_->setObjectName("toolBtn");
    cancelGsBtn_->setMinimumHeight(36);
    for (auto *b : {cancelAllBtn_, cancelGtjaBtn_, cancelGsBtn_}) {
        b->setCursor(Qt::PointingHandCursor);
    }
    canRow->addWidget(cancelAllBtn_, 2);
    canRow->addWidget(cancelGtjaBtn_, 1);
    canRow->addWidget(cancelGsBtn_, 1);
    orderLay->addLayout(canRow);

    connect(cancelAllBtn_, &QPushButton::clicked, this, [this]() { onCancelClicked({"gtja", "guosheng"}); });
    connect(cancelGtjaBtn_, &QPushButton::clicked, this, [this]() { onCancelClicked({"gtja"}); });
    connect(cancelGsBtn_, &QPushButton::clicked, this, [this]() { onCancelClicked({"guosheng"}); });

    root->addWidget(orderCard);

    // 3. Execution Log Card
    auto *logCard = new QFrame;
    logCard->setObjectName("card");
    auto *logLay = new QVBoxLayout(logCard);
    logLay->setContentsMargins(12, 10, 12, 10);
    logLay->setSpacing(6);

    auto *logHead = new QHBoxLayout;
    auto *logTitle = new QLabel("实时执行回报");
    logTitle->setStyleSheet("color:#94a3b8; font-weight:600;");
    auto *clearLogBtn = new QPushButton("清空日志");
    clearLogBtn->setObjectName("toolBtn");
    clearLogBtn->setFixedHeight(24);
    logHead->addWidget(logTitle);
    logHead->addStretch();
    logHead->addWidget(clearLogBtn);
    logLay->addLayout(logHead);

    logView_ = new QTextEdit;
    logView_->setReadOnly(true);
    logView_->setObjectName("logView");
    logLay->addWidget(logView_);
    root->addWidget(logCard, 1);

    connect(clearLogBtn, &QPushButton::clicked, logView_, &QTextEdit::clear);
}

void TradeWindow::applyDarkTheme() {
    setStyleSheet(R"(
        QMainWindow, QWidget {
            background-color: #0b1120;
            color: #e2e8f0;
            font-family: -apple-system, "PingFang SC", "Helvetica Neue", sans-serif;
            font-size: 13px;
        }
        QFrame#card {
            background-color: #131c31;
            border: 1px solid #24324d;
            border-radius: 10px;
        }
        QLabel#badgeOk {
            background-color: #052e16; color: #4ade80; border: 1px solid #166534;
            border-radius: 6px; padding: 3px 10px; font-weight: 600;
        }
        QLabel#badgeWarn {
            background-color: #422006; color: #facc15; border: 1px solid #854d0e;
            border-radius: 6px; padding: 3px 10px; font-weight: 600;
        }
        QLabel#badgeErr {
            background-color: #450a0a; color: #f87171; border: 1px solid #991b1b;
            border-radius: 6px; padding: 3px 10px; font-weight: 600;
        }
        QLabel#badgeMuted {
            background-color: #1e293b; color: #cbd5e1; border: 1px solid #334155;
            border-radius: 6px; padding: 3px 10px;
        }
        QLabel#busyLbl { color: #38bdf8; font-weight: 600; }
        QLabel#quoteTitle { color: #f8fafc; font-size: 15px; font-weight: 700; }
        QLabel#estLbl { color: #fbbf24; font-weight: 600; }
        QLineEdit, QDoubleSpinBox, QSpinBox, QComboBox {
            background-color: #0f172a;
            border: 1px solid #334155;
            border-radius: 6px;
            padding: 6px 10px;
            color: #f8fafc;
            font-size: 14px;
        }
        QLineEdit:focus, QDoubleSpinBox:focus, QSpinBox:focus {
            border-color: #38bdf8;
        }
        QPushButton#readyBtn {
            background-color: #059669; border: 1px solid #10b981;
            border-radius: 6px; padding: 5px 14px; color: #ffffff; font-weight: 700;
        }
        QPushButton#readyBtn:hover { background-color: #10b981; }
        QPushButton#toolBtn, QPushButton#qtyBtn {
            background-color: #1e293b;
            border: 1px solid #334155;
            border-radius: 6px;
            padding: 5px 12px;
            color: #e2e8f0;
        }
        QPushButton#toolBtn:hover, QPushButton#qtyBtn:hover {
            background-color: #334155;
            border-color: #475569;
        }
        QPushButton#upBtn {
            background-color: #450a0a; border: 1px solid #dc2626;
            border-radius: 6px; padding: 5px 12px; color: #fca5a5; font-weight: 600;
        }
        QPushButton#upBtn:hover { background-color: #7f1d1d; }
        QPushButton#downBtn {
            background-color: #052e16; border: 1px solid #16a34a;
            border-radius: 6px; padding: 5px 12px; color: #86efac; font-weight: 600;
        }
        QPushButton#downBtn:hover { background-color: #14532d; }
        QPushButton#buyBtn {
            background-color: #dc2626; border: none; border-radius: 8px;
            color: #ffffff; font-size: 16px; font-weight: 700;
        }
        QPushButton#buyBtn:hover { background-color: #ef4444; }
        QPushButton#buyBtn:disabled { background-color: #475569; color: #94a3b8; }
        QPushButton#sellBtn {
            background-color: #2563eb; border: none; border-radius: 8px;
            color: #ffffff; font-size: 16px; font-weight: 700;
        }
        QPushButton#sellBtn:hover { background-color: #3b82f6; }
        QPushButton#sellBtn:disabled { background-color: #475569; color: #94a3b8; }
        QPushButton#cancelBtn {
            background-color: #b45309; border: 1px solid #f59e0b; border-radius: 7px;
            color: #fef3c7; font-size: 14px; font-weight: 700;
        }
        QPushButton#cancelBtn:hover { background-color: #d97706; }
        QTextEdit#logView {
            background-color: #090e1a;
            border: 1px solid #1e293b;
            border-radius: 6px;
            font-family: "Menlo", "SF Mono", monospace;
            font-size: 12px;
            color: #cbd5e1;
        }
        QCheckBox { spacing: 6px; color: #e2e8f0; font-size: 13px; }
    )");
}

void TradeWindow::startBackend() {
    proc_ = new QProcess(this);
    connect(proc_, &QProcess::readyReadStandardOutput, this, &TradeWindow::onRpcReadyRead);
    connect(proc_, QOverload<int, QProcess::ExitStatus>::of(&QProcess::finished),
            this, &TradeWindow::onRpcFinished);

    const QString bin = findBackendBinary();
    appendLog(QString("<span style='color:#64748b'>启动常驻引擎: %1 --rpc</span>").arg(bin.toHtmlEscaped()));
    proc_->start(bin, {"--rpc"});
    if (!proc_->waitForStarted(3000)) {
        connBadge_->setText("● 引擎启动失败");
        connBadge_->setObjectName("badgeErr");
        connBadge_->style()->polish(connBadge_);
        appendLog("<span style='color:#f87171'>无法启动 tdx-trade，请确认 ~/.local/bin/tdx-trade 存在</span>");
    }
}

QString TradeWindow::sendRpc(const QJsonObject &req) {
    if (!proc_ || proc_->state() != QProcess::Running) {
        appendLog("<span style='color:#f87171'>后端引擎未运行</span>");
        return {};
    }
    QJsonObject payload = req;
    const QString id = QString::number(++reqSeq_);
    payload["id"] = id;
    QByteArray line = QJsonDocument(payload).toJson(QJsonDocument::Compact);
    line.append('\n');
    proc_->write(line);
    return id;
}

void TradeWindow::onRpcReadyRead() {
    stdoutBuf_.append(proc_->readAllStandardOutput());
    while (true) {
        int nl = stdoutBuf_.indexOf('\n');
        if (nl < 0) break;
        QByteArray line = stdoutBuf_.left(nl).trimmed();
        stdoutBuf_.remove(0, nl + 1);
        if (line.isEmpty()) continue;

        QJsonParseError perr;
        QJsonDocument doc = QJsonDocument::fromJson(line, &perr);
        if (perr.error != QJsonParseError::NoError || !doc.isObject()) continue;
        handleRpcResponse(doc.object());
    }
}

void TradeWindow::onRpcFinished(int exitCode, QProcess::ExitStatus) {
    connBadge_->setText("● 引擎已断开");
    connBadge_->setObjectName("badgeErr");
    connBadge_->style()->polish(connBadge_);
    appendLog(QString("<span style='color:#f87171'>后端进程退出 (code=%1)，2秒后自动重连...</span>").arg(exitCode));
    QTimer::singleShot(2000, this, [this]() {
        if (proc_) {
            proc_->deleteLater();
            proc_ = nullptr;
        }
        startBackend();
    });
}

void TradeWindow::handleRpcResponse(const QJsonObject &obj) {
    if (obj["type"].toString() == "ready") {
        connBadge_->setText("● 已连 " + obj["agent"].toString());
        connBadge_->setObjectName("badgeOk");
        connBadge_->style()->polish(connBadge_);
        appendLog(QString("<span style='color:#4ade80'>长连接就绪 → %1 (%2)</span>")
                      .arg(obj["server"].toString(), obj["agent"].toString()));
        // Auto-run doctor on startup to populate badges
        onDoctorClicked();
        return;
    }

    const QString op = obj["op"].toString();
    const bool ok = obj["ok"].toBool();
    const qint64 ms = obj["total_ms"].toVariant().toLongLong();
    setBusy(false);

    if (op == "quote") {
        if (!ok) {
            quoteTitleLbl_->setText("未找到");
            return;
        }
        QJsonObject q = obj["quote"].toObject();
        curCode_ = q["code"].toString();
        curName_ = q["name"].toString();
        curNow_ = q["now"].toDouble();
        curLimitUp_ = q["limit_up"].toDouble();
        curLimitDown_ = q["limit_down"].toDouble();
        quoteTitleLbl_->setText(QString("%1 (%2)").arg(curName_, curCode_));
        quoteNowLbl_->setText(QString("现价: %1").arg(curNow_, 0, 'f', 2));
        quoteUpLbl_->setText(QString("涨停: %1").arg(curLimitUp_, 0, 'f', 2));
        quoteDownLbl_->setText(QString("跌停: %1").arg(curLimitDown_, 0, 'f', 2));
        if (curNow_ > 0) {
            priceSpin_->setValue(curNow_);
        }
        updateEstAmount();
        return;
    }

    if (op == "doctor") {
        if (!ok) {
            appendLog(QString("<span style='color:#f87171'>体检失败: %1</span>").arg(obj["err"].toString().toHtmlEscaped()));
            return;
        }
        QJsonObject gtja = obj["gtja"].toObject();
        QJsonObject gs = obj["gs"].toObject();
        QJsonObject health = obj["health"].toObject();
        bool gtjaOn = gtja["online"].toBool();
        bool gsOn = gs["online"].toBool();

        QString gtjaTxt = gtjaOn ? "国泰海通: 在线" : "国泰海通: 离线";
        QJsonArray texts = gtja["summary"].toObject()["texts"].toArray();
        for (const auto &t : texts) {
            QString s = t.toString();
            if (s.contains("可用")) {
                int idx = s.indexOf("可用");
                gtjaTxt = "国泰: " + s.mid(idx, 18).trimmed();
                break;
            }
        }
        gtjaBadge_->setText(gtjaTxt);
        gtjaBadge_->setObjectName(gtjaOn ? "badgeOk" : "badgeErr");
        gtjaBadge_->style()->polish(gtjaBadge_);

        gsBadge_->setText(gsOn ? "国盛睿: 在线" : "国盛睿: 离线");
        gsBadge_->setObjectName(gsOn ? "badgeOk" : "badgeErr");
        gsBadge_->style()->polish(gsBadge_);

        appendLog(QString("<span style='color:#38bdf8'>[体检完成 %1ms]</span> trade-agent v%2 | 国泰=%3 | 国盛=%4")
                      .arg(ms)
                      .arg(health["version"].toString())
                      .arg(gtjaOn ? "在线" : "离线")
                      .arg(gsOn ? "在线" : "离线"));
        return;
    }

    if (op == "order") {
        QJsonObject q = obj["quote"].toObject();
        QString stockDesc = q.isEmpty() ? symbolEdit_->text().trimmed()
                                        : QString("%1(%2)").arg(q["name"].toString(), q["code"].toString());
        QJsonObject results = obj["results"].toObject();
        QStringList parts;
        for (auto it = results.begin(); it != results.end(); ++it) {
            QJsonObject bm = it.value().toObject();
            bool bok = bm["ok"].toBool();
            QString color = bok ? "#4ade80" : "#f87171";
            QString detail = bok
                                 ? QString("OK (%1ms)").arg(bm["elapsed_ms"].toVariant().toLongLong())
                                 : QString("FAIL: %1").arg(bm["err"].toString().toHtmlEscaped());
            parts << QString("<span style='color:%1'>%2: %3</span>").arg(color, it.key(), detail);
        }
        QString headColor = ok ? "#4ade80" : "#f87171";
        appendLog(QString("<b style='color:%1'>[委托 %2ms]</b> %3 | 价 %4 × %5股 | %6")
                      .arg(headColor)
                      .arg(ms)
                      .arg(stockDesc.toHtmlEscaped())
                      .arg(obj["price"].toDouble(), 0, 'f', 2)
                      .arg(obj["qty"].toInt())
                      .arg(parts.isEmpty() ? obj["err"].toString().toHtmlEscaped() : parts.join(" | ")));
        return;
    }

    if (op == "cancel") {
        QJsonObject results = obj["results"].toObject();
        QStringList parts;
        for (auto it = results.begin(); it != results.end(); ++it) {
            QJsonObject bm = it.value().toObject();
            bool bok = bm["ok"].toBool();
            QString color = bok ? "#fbbf24" : "#f87171";
            QString detail = bok
                                 ? QString("已撤 (%1ms)").arg(bm["elapsed_ms"].toVariant().toLongLong())
                                 : QString("失败: %1").arg(bm["err"].toString().toHtmlEscaped());
            parts << QString("<span style='color:%1'>%2: %3</span>").arg(color, it.key(), detail);
        }
        appendLog(QString("<b style='color:#fbbf24'>[撤单 %1ms]</b> %2")
                      .arg(ms)
                      .arg(parts.isEmpty() ? obj["err"].toString().toHtmlEscaped() : parts.join(" | ")));
        return;
    }

    if (op == "funds") {
        QString jsonStr = QString::fromUtf8(QJsonDocument(obj).toJson(QJsonDocument::Compact));
        appendLog(QString("<span style='color:#38bdf8'>[资金缓存 %1ms]</span> %2").arg(ms).arg(jsonStr.left(260).toHtmlEscaped()));
        return;
    }

    if (op == "ready") {
        QJsonObject gtja = obj["gtja"].toObject();
        QJsonObject gs = obj["gs"].toObject();
        bool gtjaOn = gtja["online"].toBool();
        bool gsOn = gs["online"].toBool();
        gtjaBadge_->setText(gtjaOn ? "国泰海通: 在线" : "国泰海通: 离线");
        gtjaBadge_->setObjectName(gtjaOn ? "badgeOk" : "badgeErr");
        gtjaBadge_->style()->polish(gtjaBadge_);
        gsBadge_->setText(gsOn ? "国盛睿: 在线" : "国盛睿: 离线");
        gsBadge_->setObjectName(gsOn ? "badgeOk" : "badgeErr");
        gsBadge_->style()->polish(gsBadge_);
        QString color = ok ? "#4ade80" : "#fbbf24";
        appendLog(QString("<b style='color:%1'>[一键全部就绪 %2ms]</b> 国泰=%3 | 国盛=%4 (已登录并左右分屏)")
                      .arg(color)
                      .arg(ms)
                      .arg(gtjaOn ? "在线" : "离线")
                      .arg(gsOn ? "在线" : "离线"));
        return;
    }

    if (op == "login" || op == "tile" || op == "passwd" || op == "autologin") {
        QString color = ok ? "#4ade80" : "#f87171";
        QString jsonStr = QString::fromUtf8(QJsonDocument(obj).toJson(QJsonDocument::Compact));
        appendLog(QString("<span style='color:%1'>[%2 %3ms]</span> %4")
                      .arg(color, op)
                      .arg(ms)
                      .arg(jsonStr.left(260).toHtmlEscaped()));
        if (op == "login" && ok) {
            onDoctorClicked();
        }
        return;
    }
}

QStringList TradeWindow::selectedBrokers() const {
    QStringList list;
    if (chkGtja_->isChecked()) list << "gtja";
    if (chkGs_->isChecked()) list << "guosheng";
    return list;
}

void TradeWindow::onQueryQuote() {
    QString q = symbolEdit_->text().trimmed();
    if (q.isEmpty()) return;
    sendRpc({{"op", "quote"}, {"query", q}});
}

void TradeWindow::submitOrder(const QString &side) {
    QStringList brokers = selectedBrokers();
    if (brokers.isEmpty()) {
        QMessageBox::warning(this, "未选账户", "请至少勾选一个交易账户。");
        return;
    }
    QString q = curCode_.isEmpty() ? symbolEdit_->text().trimmed() : curCode_;
    if (q.isEmpty()) {
        QMessageBox::warning(this, "缺少标的", "请输入股票代码或中文名。");
        return;
    }
    double price = priceSpin_->value();
    int qty = qtySpin_->value();
    if (qty <= 0 || qty % 100 != 0) {
        QMessageBox::warning(this, "股数无效", "股数必须是 100 的正整数倍。");
        return;
    }

    QJsonArray bArr;
    for (const QString &b : brokers) bArr.append(b);

    setBusy(true, side == "buy" ? "正在执行买入..." : "正在执行卖出...");
    sendRpc({
        {"op", "order"},
        {"side", side},
        {"code", q},
        {"price", price},
        {"qty", qty},
        {"brokers", bArr},
        {"prefill_only", chkPrefill_->isChecked()},
        {"no_dialog", chkNoDialog_->isChecked()},
    });
}

void TradeWindow::onBuyClicked() { submitOrder("buy"); }
void TradeWindow::onSellClicked() { submitOrder("sell"); }

void TradeWindow::onCancelClicked(const QStringList &brokers) {
    QJsonArray bArr;
    for (const QString &b : brokers) bArr.append(b);
    setBusy(true, "正在撤单...");
    sendRpc({
        {"op", "cancel"},
        {"brokers", bArr},
        {"scope", "all"},
        {"no_dialog", chkNoDialog_->isChecked()},
    });
}

void TradeWindow::onDoctorClicked() {
    setBusy(true, "正在体检...");
    sendRpc({{"op", "doctor"}});
}

void TradeWindow::onLoginClicked() {
    setBusy(true, "正在自动登录两家券商...");
    sendRpc({{"op", "login"}});
}

void TradeWindow::onTileClicked() {
    setBusy(true, "正在左右分屏...");
    sendRpc({{"op", "tile"}});
}

void TradeWindow::onFundsClicked() {
    setBusy(true, "刷新资金...");
    sendRpc({{"op", "funds"}});
}

void TradeWindow::onSettingsClicked() {
    QDialog dlg(this);
    dlg.setWindowTitle("密码与每日自动登录设置");
    dlg.resize(380, 220);
    auto *lay = new QFormLayout(&dlg);

    auto *brokerBox = new QComboBox;
    brokerBox->addItem("国泰海通 (gtja)", "gtja");
    brokerBox->addItem("国盛睿 (guosheng)", "guosheng");
    auto *pwEdit = new QLineEdit;
    pwEdit->setEchoMode(QLineEdit::Password);
    pwEdit->setPlaceholderText("留空则不修改密码");

    auto *autoChk = new QCheckBox("工作日自动登录");
    autoChk->setChecked(true);
    auto *timeEdit = new QLineEdit("08:55");

    lay->addRow("更新密码券商:", brokerBox);
    lay->addRow("新交易密码:", pwEdit);
    lay->addRow("每日自动登录:", autoChk);
    lay->addRow("触发时间 (HH:MM):", timeEdit);

    auto *btns = new QDialogButtonBox(QDialogButtonBox::Ok | QDialogButtonBox::Cancel);
    lay->addRow(btns);
    connect(btns, &QDialogButtonBox::accepted, &dlg, &QDialog::accept);
    connect(btns, &QDialogButtonBox::rejected, &dlg, &QDialog::reject);

    if (dlg.exec() == QDialog::Accepted) {
        if (!pwEdit->text().trimmed().isEmpty()) {
            sendRpc({
                {"op", "passwd"},
                {"broker", brokerBox->currentData().toString()},
                {"password", pwEdit->text().trimmed()},
            });
        }
        sendRpc({
            {"op", "autologin"},
            {"enabled", autoChk->isChecked()},
            {"time", timeEdit->text().trimmed()},
        });
    }
}

void TradeWindow::updateEstAmount() {
    double amt = priceSpin_->value() * qtySpin_->value();
    estAmountLbl_->setText(QString("预估金额: ¥%L1").arg(amt, 0, 'f', 2));
}

void TradeWindow::appendLog(const QString &html) {
    QString ts = QDateTime::currentDateTime().toString("HH:mm:ss");
    logView_->append(QString("<span style='color:#64748b'>[%1]</span> %2").arg(ts, html));
}

void TradeWindow::setBusy(bool busy, const QString &statusText) {
    busyLabel_->setText(busy ? statusText : "");
    buyBtn_->setEnabled(!busy);
    sellBtn_->setEnabled(!busy);
    cancelAllBtn_->setEnabled(!busy);
}
