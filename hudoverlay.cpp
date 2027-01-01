#include "hudoverlay.h"

#include <QDir>
#include <QFile>
#include <QTimer>
#include <QGuiApplication>
#include <QJsonArray>
#include <QJsonDocument>
#include <QJsonObject>
#include <QNetworkReply>
#include <QNetworkRequest>
#include <QPainter>
#include <QMouseEvent>
#include <QScreen>
#include <QUrl>
#include <algorithm>
#include <cmath>
#include <sqlite3.h>

namespace {
double ceil2(double v) {
    return std::ceil(v * 100.0) / 100.0;
}

double round2(double v) {
    return std::floor(v * 100.0 + 0.5) / 100.0;
}

QColor devLevelColor(const DeviationInfo &d) {
    if (d.triggered10 || d.triggered30) return QColor(255, 45, 45);          // 亮红：已触发
    if (d.dev10 >= 90.0 || d.tomorrowZtTriggers) return QColor(255, 110, 0); // 亮橙：高危/明板触发
    if (d.dev10 >= 70.0 || d.dev30 >= 140.0) return QColor(255, 210, 0);     // 金黄：逼近观察
    return QColor(145, 165, 180);                                            // 淡灰蓝：安全
}
} // namespace

HudOverlay::HudOverlay(QWidget *parent)
    : QWidget(parent), m_nam(new QNetworkAccessManager(this)) {
    setWindowFlags(Qt::Window
                   | Qt::FramelessWindowHint
                   | Qt::WindowStaysOnTopHint
                   | Qt::WindowTransparentForInput
                   | Qt::WindowDoesNotAcceptFocus);
    setAttribute(Qt::WA_TranslucentBackground, true);
    setAttribute(Qt::WA_TransparentForMouseEvents, true);
    setAttribute(Qt::WA_ShowWithoutActivating, true);
    setFocusPolicy(Qt::NoFocus);

    const QRect avail = QGuiApplication::primaryScreen()->availableGeometry();
    // Keep exact original full-screen click-through coordinate frame so (12, 68) stays pixel-identical
    setGeometry(avail.left(), avail.top(), avail.width(), avail.height());

    fetchIndexBarsIfNeeded();
    fetchLiveIndexQuotes();
}

QString HudOverlay::toTencentSymbol(const QString &key) {
    if (key.size() != 7) return {};
    if (key == "1999998") return "sh000002"; // 上证A指
    if (key == "1999999") return "sh000001"; // 上证指数
    const QChar m = key[0];
    const QString c = key.mid(1);
    if (m == '1') return "sh" + c;
    if (m == '0') return "sz" + c;
    if (m == '2') return "bj" + c;
    return "sh" + c;
}

void HudOverlay::setAgentVmIp(const QString &vmIp) {
    if (!vmIp.isEmpty()) {
        m_agentBaseUrl = QString("http://%1:19876").arg(vmIp);
    }
    fetchIndexBarsIfNeeded();
    fetchLiveIndexQuotes();
    if (!m_snap.stockKey.isEmpty()) {
        fetchStockBarsForDeviation(m_snap.stockKey);
    }
}

QString HudOverlay::dbPath() const {
    return QDir::homePath() + "/.tdx_local_data/market.db";
}

void HudOverlay::cycleOpacity() {
    static const double levels[3] = {0.75, 0.90, 1.0};
    m_opacityIdx = (m_opacityIdx + 1) % 3;
    m_opacity = levels[m_opacityIdx];
    update();
}

QString HudOverlay::opacityLabel() const {
    if (m_opacityIdx == 0) return "半透明";
    if (m_opacityIdx == 1) return "微透";
    return "原生不透明";
}

void HudOverlay::setAlwaysOnTop(bool onTop) {
    const bool wasVisible = isVisible();
    Qt::WindowFlags f = Qt::Window
                        | Qt::FramelessWindowHint
                        | Qt::WindowTransparentForInput
                        | Qt::WindowDoesNotAcceptFocus;
    if (onTop) f |= Qt::WindowStaysOnTopHint;
    setWindowFlags(f);
    setAttribute(Qt::WA_TranslucentBackground, true);
    setAttribute(Qt::WA_TransparentForMouseEvents, true);
    setAttribute(Qt::WA_ShowWithoutActivating, true);
    if (wasVisible) show();
}

void HudOverlay::updateSnapshot(const HudSnapshot &snap) {
    m_snap = snap;
    if (!m_snap.stockKey.isEmpty() && !m_snap.cycle.valid) {
        m_snap.cycle = queryStockCycle(m_snap.stockKey);
    }
    if (!m_snap.stockKey.isEmpty()) {
        if (m_devCache.contains(m_snap.stockKey)) {
            m_snap.deviation = m_devCache.value(m_snap.stockKey);
        } else {
            fetchStockBarsForDeviation(m_snap.stockKey);
        }
    }
    update();
}

void HudOverlay::requestDeviations(const QStringList &stockKeys) {
    fetchIndexBarsIfNeeded();
    fetchLiveIndexQuotes();
    for (const QString &k : stockKeys) {
        if (k.size() == 7 && (!m_stockBarsCache.contains(k) || isBarsCacheStale(k, m_stockBarsCache.value(k)))) {
            fetchStockBarsForDeviation(k);
        }
    }
}

void HudOverlay::updateLiveQuotes(const QMap<QString, PeerQuote> &quotes) {
    QStringList changedKeys;
    for (auto it = quotes.begin(); it != quotes.end(); ++it) {
        const PeerQuote &q = it.value();
        if (q.price > 0 && q.tradeDate > 0) {
            m_liveStockQuotes[it.key()] = {q.tradeDate, q.price};
        }
    }
    fetchIndexBarsIfNeeded();
    fetchLiveIndexQuotes();
    for (auto it = quotes.begin(); it != quotes.end(); ++it) {
        const PeerQuote &q = it.value();
        if (q.price > 0 && q.tradeDate > 0) {
            if (m_stockBarsCache.contains(it.key()) &&
                !isBarsCacheStale(it.key(), m_stockBarsCache.value(it.key()))) {
                changedKeys.append(it.key());
            } else {
                fetchStockBarsForDeviation(it.key());
            }
        }
    }
    if (!changedKeys.isEmpty()) {
        recomputeCachedStocks(changedKeys);
    }
}

DeviationInfo HudOverlay::cachedDeviation(const QString &stockKey) const {
    return m_devCache.value(stockKey);
}

void HudOverlay::fetchLiveIndexQuotes() {
    const qint64 nowMs = QDateTime::currentMSecsSinceEpoch();
    if (m_liveIndexInFlight || (nowMs - m_lastLiveIndexMs < 2000 && !m_liveIndexQuotes.isEmpty())) {
        return;
    }
    m_liveIndexInFlight = true;
    m_lastLiveIndexMs = nowMs;

    const QStringList idxKeys = {"1999998", "1000001", "1000688", "0399107", "0399102"};
    QStringList syms;
    for (const QString &ik : idxKeys) syms.append(toTencentSymbol(ik));

    QUrl url("http://qt.gtimg.cn/q=" + syms.join(','));
    QNetworkRequest req(url);
    req.setRawHeader("User-Agent", "Mozilla/5.0");
    QNetworkReply *reply = m_nam->get(req);
    connect(reply, &QNetworkReply::finished, this, [this, reply, idxKeys]() {
        m_liveIndexInFlight = false;
        const QByteArray raw = reply->readAll();
        const bool ok = (reply->error() == QNetworkReply::NoError);
        reply->deleteLater();
        if (!ok || raw.isEmpty()) return;

        const QString text = QString::fromLatin1(raw).trimmed();
        const QStringList lines = text.split('\n', Qt::SkipEmptyParts);
        bool updated = false;
        for (int i = 0; i < qMin(lines.size(), idxKeys.size()); ++i) {
            const QStringList p = lines[i].split('~');
            if (p.size() > 30) {
                const double price = p[3].toDouble();
                const int td = p[30].trimmed().left(8).toInt();
                if (price > 0 && td > 0) {
                    m_liveIndexQuotes[idxKeys[i]] = {td, price};
                    updated = true;
                }
            }
        }
        if (updated) {
            fetchIndexBarsIfNeeded();
            recomputePendingStocks();
            if (!m_snap.stockKey.isEmpty()) {
                if (m_stockBarsCache.contains(m_snap.stockKey) &&
                    !isBarsCacheStale(m_snap.stockKey, m_stockBarsCache.value(m_snap.stockKey))) {
                    recomputeCachedStocks({m_snap.stockKey});
                } else {
                    fetchStockBarsForDeviation(m_snap.stockKey);
                }
            }
        }
    });
}

QString HudOverlay::toEastmoneySecid(const QString &key) {
    if (key == "1999998") return QStringLiteral("1.000002"); // 上证A指
    if (key.size() != 7) return {};
    const QString code = key.mid(1);
    if (key[0] == '1') return "1." + code;
    return "0." + code; // 深市(0) & 北交所(2) 在东财均为 0.
}

void HudOverlay::fetchEastmoneyBarsForKey(const QString &key, bool isIndex, bool fromPrewarm) {
    const QString sym = toTencentSymbol(key);
    if (sym.isEmpty() || m_emBackfillInFlight.contains(key)) {
        if (fromPrewarm) {
            m_prewarmActive = qMax(0, m_prewarmActive - 1);
            pumpPrewarmQueue();
        }
        return;
    }
    m_emBackfillInFlight.insert(key);

    // Primary source: proxy.finance.qq.com (fast, stable TLS); falls back to web.ifzq.gtimg.cn then local TDX agent
    const QString urlStr = QString(
        "https://proxy.finance.qq.com/ifzqgtimg/appstock/app/newfqkline/get?param=%1,day,,,45,qfq").arg(sym);
    QNetworkRequest req{QUrl(urlStr)};
    req.setTransferTimeout(5000);
    req.setRawHeader("User-Agent", "Mozilla/5.0");
    QNetworkReply *reply = m_nam->get(req);

    auto parseBars = [](const QByteArray &payload, const QString &symbol) -> QVector<DailyBarLite> {
        const QJsonObject symObj = QJsonDocument::fromJson(payload).object().value("data").toObject().value(symbol).toObject();
        QJsonArray klines = symObj.value("qfqday").toArray();
        if (klines.isEmpty()) klines = symObj.value("day").toArray();
        QVector<DailyBarLite> out;
        out.reserve(klines.size());
        for (const QJsonValue &v : klines) {
            const QJsonArray row = v.toArray();
            if (row.size() < 3) continue;
            const int dt = row[0].toString().remove('-').toInt();
            const double cl = row[2].toString().toDouble();
            if (dt > 0 && cl > 0) out.append({dt, cl});
        }
        return out;
    };

    auto applyBars = [this](const QString &k, bool idxFlag, const QVector<DailyBarLite> &bars) {
        const int liveDt = latestLiveTradeDate();
        const int markDt = (liveDt > 0) ? liveDt : (!bars.isEmpty() ? bars.back().date : 0);
        if (markDt > 0) m_barsFetchedTradeDate[k] = markDt;
        if (idxFlag) {
            m_indexBars[k] = bars;
            recomputePendingStocks();
            if (!m_snap.stockKey.isEmpty() && m_stockBarsCache.contains(m_snap.stockKey)) {
                recomputeCachedStocks({m_snap.stockKey});
            }
        } else {
            m_stockBarsCache[k] = bars;
            DeviationInfo info = computeDeviation(k, bars);
            if (info.valid) {
                m_devCache[k] = info;
                if (m_snap.stockKey == k) {
                    m_snap.deviation = info;
                    update();
                }
                emit deviationUpdated(k);
            } else {
                m_pendingCompute.insert(k);
            }
        }
    };

    connect(reply, &QNetworkReply::finished, this, [this, reply, key, sym, isIndex, fromPrewarm, parseBars, applyBars]() {
        const QByteArray raw = reply->readAll();
        const bool ok = (reply->error() == QNetworkReply::NoError);
        reply->deleteLater();

        QVector<DailyBarLite> bars = (ok && !raw.isEmpty()) ? parseBars(raw, sym) : QVector<DailyBarLite>{};
        if (!bars.isEmpty()) {
            m_emBackfillInFlight.remove(key);
            if (fromPrewarm) {
                m_prewarmActive = qMax(0, m_prewarmActive - 1);
                pumpPrewarmQueue();
            }
            applyBars(key, isIndex, bars);
            return;
        }

        // Secondary online retry: web.ifzq.gtimg.cn
        const QString backupUrl = QString(
            "https://web.ifzq.gtimg.cn/appstock/app/kline/kline?param=%1,day,,,45").arg(sym);
        QNetworkRequest req2{QUrl(backupUrl)};
        req2.setTransferTimeout(5000);
        req2.setRawHeader("User-Agent", "Mozilla/5.0");
        QNetworkReply *reply2 = m_nam->get(req2);
        connect(reply2, &QNetworkReply::finished, this, [this, reply2, key, sym, isIndex, fromPrewarm, parseBars, applyBars]() {
            m_emBackfillInFlight.remove(key);
            if (fromPrewarm) {
                m_prewarmActive = qMax(0, m_prewarmActive - 1);
                pumpPrewarmQueue();
            }
            const QByteArray raw2 = reply2->readAll();
            const bool ok2 = (reply2->error() == QNetworkReply::NoError);
            reply2->deleteLater();
            QVector<DailyBarLite> bars2 = (ok2 && !raw2.isEmpty()) ? parseBars(raw2, sym) : QVector<DailyBarLite>{};
            if (!bars2.isEmpty()) {
                applyBars(key, isIndex, bars2);
            } else {
                fetchTdxFallbackBarsForKey(key, isIndex);
            }
        });
    });
}

void HudOverlay::fetchTdxFallbackBarsForKey(const QString &key, bool isIndex) {
    if (m_agentBaseUrl.isEmpty() || key.size() != 7 || m_inFlight.contains(key)) return;
    m_inFlight.insert(key);

    QUrl url(QString("%1/data/bars?key=%2&period=day&limit=45").arg(m_agentBaseUrl, key));
    QNetworkReply *reply = m_nam->get(QNetworkRequest(url));
    connect(reply, &QNetworkReply::finished, this, [this, reply, key, isIndex]() {
        m_inFlight.remove(key);
        const QByteArray raw = reply->readAll();
        const bool ok = (reply->error() == QNetworkReply::NoError);
        reply->deleteLater();
        if (!ok || raw.isEmpty()) return;

        const QJsonObject obj = QJsonDocument::fromJson(raw).object();
        if (!obj.value("ok").toBool()) return;
        QVector<DailyBarLite> bars;
        for (const QJsonValue &v : obj.value("bars").toArray()) {
            const QJsonObject bo = v.toObject();
            const int dt = bo.value("date").toString().toInt();
            const double cl = bo.value("close").toDouble();
            if (dt > 0 && cl > 0) bars.append({dt, cl});
        }
        if (bars.isEmpty()) return;
        const int liveDt = latestLiveTradeDate();
        const int markDt = (liveDt > 0) ? liveDt : bars.back().date;
        if (markDt > 0) m_barsFetchedTradeDate[key] = markDt;

        if (isIndex) {
            m_indexBars[key] = bars;
            recomputePendingStocks();
            if (!m_snap.stockKey.isEmpty() && m_stockBarsCache.contains(m_snap.stockKey)) {
                recomputeCachedStocks({m_snap.stockKey});
            }
        } else {
            m_stockBarsCache[key] = bars;
            DeviationInfo info = computeDeviation(key, bars);
            if (info.valid) {
                m_devCache[key] = info;
                if (m_snap.stockKey == key) {
                    m_snap.deviation = info;
                    update();
                }
                emit deviationUpdated(key);
            } else {
                m_pendingCompute.insert(key);
            }
        }
    });
}

int HudOverlay::latestLiveTradeDate() const {
    int maxDt = 0;
    for (auto it = m_liveIndexQuotes.constBegin(); it != m_liveIndexQuotes.constEnd(); ++it) {
        if (it.value().date > maxDt) maxDt = it.value().date;
    }
    for (auto it = m_liveStockQuotes.constBegin(); it != m_liveStockQuotes.constEnd(); ++it) {
        if (it.value().date > maxDt) maxDt = it.value().date;
    }
    return maxDt;
}

bool HudOverlay::isBarsCacheStale(const QString &key, const QVector<DailyBarLite> &bars) const {
    if (bars.isEmpty()) return true;
    const int liveDt = latestLiveTradeDate();
    if (liveDt <= 0) return false;
    // Whenever a new trading day arrives (liveDt > fetchedTradeDate), refresh historical K-lines once
    // so intermediate trading days are never skipped across multi-day app uptime.
    const int fetchedDt = m_barsFetchedTradeDate.value(key, 0);
    if (fetchedDt < liveDt && bars.back().date < liveDt) {
        return true;
    }
    return false;
}

void HudOverlay::prewarmWatchlist(const QStringList &stockKeys) {
    fetchIndexBarsIfNeeded();
    fetchLiveIndexQuotes();
    QSet<QString> queued(m_prewarmQueue.begin(), m_prewarmQueue.end());
    for (const QString &k : stockKeys) {
        if (k.size() != 7) continue;
        const bool fresh = m_stockBarsCache.contains(k) && !isBarsCacheStale(k, m_stockBarsCache.value(k));
        if (fresh || m_emBackfillInFlight.contains(k) || queued.contains(k)) continue;
        m_prewarmQueue.append(k);
        queued.insert(k);
    }
    pumpPrewarmQueue();
}

void HudOverlay::pumpPrewarmQueue() {
    static constexpr int kMaxPrewarmConcurrent = 6;
    while (m_prewarmActive < kMaxPrewarmConcurrent && !m_prewarmQueue.isEmpty()) {
        const QString key = m_prewarmQueue.takeFirst();
        const bool fresh = m_stockBarsCache.contains(key) && !isBarsCacheStale(key, m_stockBarsCache.value(key));
        if (fresh || m_emBackfillInFlight.contains(key)) continue;
        m_prewarmActive++;
        fetchEastmoneyBarsForKey(key, false, true);
    }
}

void HudOverlay::fetchIndexBarsIfNeeded() {
    const QStringList idxKeys = {"1999998", "1000001", "1000688", "0399107", "0399102"};
    for (const QString &ik : idxKeys) {
        if (m_indexBars.contains(ik) && !isBarsCacheStale(ik, m_indexBars[ik])) {
            continue;
        }
        fetchEastmoneyBarsForKey(ik, true, false);
    }
}

void HudOverlay::fetchStockBarsForDeviation(const QString &stockKey) {
    if (stockKey.size() != 7) return;
    fetchIndexBarsIfNeeded();
    fetchLiveIndexQuotes();
    if (m_stockBarsCache.contains(stockKey) &&
        !isBarsCacheStale(stockKey, m_stockBarsCache.value(stockKey))) {
        DeviationInfo info = computeDeviation(stockKey, m_stockBarsCache.value(stockKey));
        if (info.valid) {
            m_devCache[stockKey] = info;
            if (m_snap.stockKey == stockKey) {
                m_snap.deviation = info;
                update();
            }
            emit deviationUpdated(stockKey);
        } else {
            m_pendingCompute.insert(stockKey);
        }
        return;
    }
    fetchEastmoneyBarsForKey(stockKey, false, false);
}

void HudOverlay::recomputeCachedStocks(const QStringList &keys) {
    bool needRepaint = false;
    QStringList updatedKeys;
    for (const QString &k : keys) {
        if (!m_stockBarsCache.contains(k)) continue;
        DeviationInfo info = computeDeviation(k, m_stockBarsCache.value(k));
        if (info.valid) {
            m_devCache[k] = info;
            if (m_snap.stockKey == k) {
                m_snap.deviation = info;
                needRepaint = true;
            }
            updatedKeys.append(k);
        }
    }
    if (needRepaint) update();
    for (const QString &k : updatedKeys) {
        emit deviationUpdated(k);
    }
}

void HudOverlay::recomputePendingStocks() {
    const QSet<QString> todo = m_pendingCompute;
    m_pendingCompute.clear();
    QStringList updatedKeys;
    for (const QString &k : todo) {
        if (!m_stockBarsCache.contains(k)) continue;
        DeviationInfo info = computeDeviation(k, m_stockBarsCache.value(k));
        if (info.valid) {
            m_devCache[k] = info;
            if (m_snap.stockKey == k) {
                m_snap.deviation = info;
            }
            updatedKeys.append(k);
        } else {
            m_pendingCompute.insert(k);
        }
    }
    if (!updatedKeys.isEmpty()) {
        update();
        for (const QString &k : updatedKeys) {
            emit deviationUpdated(k);
        }
    }
}

DeviationInfo HudOverlay::computeDeviation(const QString &stockKey, const QVector<DailyBarLite> &stkBars) const {
    DeviationInfo out;
    if (stockKey.size() != 7 || stkBars.size() <= 30) return out;

    const QString code = stockKey.mid(1);
    QString idxKey, fallbackKey, boardName, idxName;
    double ztRatio = 0.10;
    if (code.startsWith("688") || code.startsWith("689")) {
        boardName = "科创板"; idxKey = "1000688"; idxName = "科创50"; ztRatio = 0.20;
    } else if (code.startsWith("60")) {
        boardName = "沪主板"; idxKey = "1999998"; idxName = "上证A指"; fallbackKey = "1000001"; ztRatio = 0.10;
    } else if (code.startsWith("30")) {
        boardName = "创业板"; idxKey = "0399102"; idxName = "创业板综"; ztRatio = 0.20;
    } else if (code.startsWith("00")) {
        boardName = "深主板"; idxKey = "0399107"; idxName = "深证A指"; ztRatio = 0.10;
    } else {
        return out;
    }

    QVector<DailyBarLite> idxBars = m_indexBars.value(idxKey);
    QString effIdxKey = idxKey;
    if (idxBars.isEmpty() && !fallbackKey.isEmpty()) {
        idxBars = m_indexBars.value(fallbackKey);
        effIdxKey = fallbackKey;
        idxName = "上证指数";
    }
    if (idxBars.isEmpty()) return out;

    auto upsertLiveBar = [](QVector<DailyBarLite> &bars, const DailyBarLite &live) {
        if (live.date <= 0 || live.close <= 0 || bars.isEmpty()) return;
        if (bars.back().date == live.date) {
            bars.back().close = live.close;
        } else if (live.date > bars.back().date) {
            bars.append(live);
        }
    };

    QVector<DailyBarLite> mergedStkBars = stkBars;
    if (m_liveStockQuotes.contains(stockKey)) {
        upsertLiveBar(mergedStkBars, m_liveStockQuotes.value(stockKey));
    }
    if (m_liveIndexQuotes.contains(effIdxKey)) {
        upsertLiveBar(idxBars, m_liveIndexQuotes.value(effIdxKey));
    }

    QMap<int, double> idxMap;
    for (const auto &b : idxBars) {
        if (b.close > 0) idxMap[b.date] = b.close;
    }

    struct Row { int date; double c; double idx; };
    QVector<Row> aligned;
    aligned.reserve(mergedStkBars.size());
    for (const auto &b : mergedStkBars) {
        auto it = idxMap.constFind(b.date);
        if (it != idxMap.constEnd() && b.close > 0 && it.value() > 0) {
            aligned.append({b.date, b.close, it.value()});
        }
    }
    const int n = aligned.size();
    if (n <= 30) return out;

    const auto &cur = aligned[n - 1];
    auto ref = [&](int k) -> const Row & { return aligned[n - 1 - k]; };

    double dArr[11] = {0};
    double maxD10 = -1e18;
    int maxN10 = 1;
    int trigN10 = 0;
    for (int k = 1; k <= 10; ++k) {
        const auto &r = ref(k);
        const double dk = (cur.c / r.c - cur.idx / r.idx) * 100.0;
        dArr[k] = dk;
        if (dk > maxD10) { maxD10 = dk; maxN10 = k; }
        if (trigN10 == 0 && dk >= 100.0) trigN10 = k;
    }
    const int effN10 = (trigN10 > 0) ? trigN10 : maxN10;
    const auto &base10 = ref(effN10);

    // 30日内极值与固定30日
    double minC30 = cur.c;
    int lowB30Raw = 0;
    for (int i = 0; i < 30; ++i) {
        const double c = ref(i).c;
        if (c < minC30) { minC30 = c; lowB30Raw = i; }
    }
    const int lowB30 = qMax(1, lowB30Raw);
    const double dynD30 = (cur.c / ref(lowB30).c - cur.idx / ref(lowB30).idx) * 100.0;
    const double fixD30 = (cur.c / ref(30).c - cur.idx / ref(30).idx) * 100.0;
    const int effN30 = (dynD30 >= fixD30) ? lowB30 : 30;
    const double maxD30 = qMax(dynD30, fixD30);
    const auto &base30 = ref(effN30);

    // 今日临界价：取 1..10 日全子区间最小触发价
    double minP100 = base10.c * (cur.idx / base10.idx + 1.0);
    for (int k = 1; k <= 10; ++k) {
        const auto &r = ref(k);
        minP100 = qMin(minP100, r.c * (cur.idx / r.idx + 1.0));
    }
    const double price100 = ceil2(minP100);
    const double price200 = ceil2(base30.c * (cur.idx / base30.idx + 2.0));

    // 明日临界价（假设指数不变，基准范围 k=0..9）
    double minM10 = cur.c * 2.0;
    for (int k = 1; k <= 9; ++k) {
        const auto &r = ref(k);
        minM10 = qMin(minM10, r.c * (cur.idx / r.idx + 1.0));
    }
    const double tomorrow100 = ceil2(minM10);

    // 后日临界价（假设指数不变，基准范围 k=0..8，滚出 T-9）
    double minD2_10 = cur.c * 2.0;
    for (int k = 1; k <= 8; ++k) {
        const auto &r = ref(k);
        minD2_10 = qMin(minD2_10, r.c * (cur.idx / r.idx + 1.0));
    }
    const double day2_100 = ceil2(minD2_10);

    // 明日30日临界价
    double minC29 = cur.c;
    int mLowB30 = 0;
    for (int i = 0; i < 29; ++i) {
        const double c = ref(i).c;
        if (c < minC29) { minC29 = c; mLowB30 = i; }
    }
    const double m30Dyn = ref(mLowB30).c * (cur.idx / ref(mLowB30).idx + 2.0);
    const double m30Fix = ref(29).c * (cur.idx / ref(29).idx + 2.0);
    const double tomorrow200 = ceil2(qMin(m30Dyn, m30Fix));

    const double tomorrowZt = round2(cur.c * (1.0 + ztRatio));

    out.valid = true;
    out.date = cur.date;
    out.close = cur.c;
    out.ztRatio = ztRatio;
    out.boardName = boardName;
    out.indexName = idxName;
    out.dev10 = dArr[effN10];
    out.n10 = effN10;
    out.baseDate10 = base10.date;
    out.baseClose10 = base10.c;
    out.triggered10 = (trigN10 > 0);
    out.price100 = price100;
    out.tomorrow100 = tomorrow100;
    out.day2_100 = day2_100;
    out.tomorrowZtPrice = tomorrowZt;
    out.tomorrowZtTriggers = (tomorrow100 <= tomorrowZt + 1e-6);
    out.dev30 = maxD30;
    out.n30 = effN30;
    out.triggered30 = (maxD30 >= 200.0);
    out.price200 = price200;
    out.tomorrow200 = tomorrow200;
    return out;
}

StockCycleInfo HudOverlay::queryStockCycle(const QString &stockKey) const {
    StockCycleInfo info;
    const QString path = dbPath();
    if (stockKey.size() != 7 || !QFile::exists(path)) return info;

    sqlite3 *db = nullptr;
    if (sqlite3_open_v2(path.toUtf8().constData(), &db, SQLITE_OPEN_READONLY, nullptr) != SQLITE_OK) {
        if (db) sqlite3_close(db);
        return info;
    }

    const char *sql = "SELECT date, high, low, close FROM daily_bars WHERE key=? AND date >= 20260620 ORDER BY date ASC";
    sqlite3_stmt *stmt = nullptr;
    QVector<int> dates;
    QVector<double> highs, lows, closes;
    if (sqlite3_prepare_v2(db, sql, -1, &stmt, nullptr) == SQLITE_OK) {
        sqlite3_bind_text(stmt, 1, stockKey.toUtf8().constData(), -1, SQLITE_TRANSIENT);
        while (sqlite3_step(stmt) == SQLITE_ROW) {
            dates.append(sqlite3_column_int(stmt, 0));
            highs.append(sqlite3_column_double(stmt, 1));
            lows.append(sqlite3_column_double(stmt, 2));
            closes.append(sqlite3_column_double(stmt, 3));
        }
        sqlite3_finalize(stmt);
    }
    sqlite3_close(db);

    if (closes.size() < 2) return info;

    info.valid = true;
    info.curClose = closes.last();
    double maxH = -1.0, minL = 1e12;
    int maxD = 0, minD = 0;
    for (int i = 0; i < highs.size(); ++i) {
        if (highs[i] > maxH) { maxH = highs[i]; maxD = dates[i]; }
        if (lows[i] > 0 && lows[i] < minL) { minL = lows[i]; minD = dates[i]; }
    }
    info.peakHigh = maxH;
    info.peakDate = maxD;
    info.rangeLow = (minL < 1e11) ? minL : info.curClose;
    info.lowDate = minD;
    if (maxH > 0) info.drawdownPct = (info.curClose - maxH) / maxH * 100.0;

    const int n = closes.size();
    if (n >= 6 && closes[n - 6] > 0) info.chg5dPct = (info.curClose - closes[n - 6]) / closes[n - 6] * 100.0;
    if (n >= 21 && closes[n - 21] > 0) info.chg20dPct = (info.curClose - closes[n - 21]) / closes[n - 21] * 100.0;

    const int maN = qMin(20, n);
    double sum = 0.0;
    for (int i = n - maN; i < n; ++i) sum += closes[i];
    const double ma20 = sum / maN;
    if (ma20 > 0) info.ma20BiasPct = (info.curClose - ma20) / ma20 * 100.0;
    return info;
}

void HudOverlay::reloadMarketBreadth() {
    m_breadth.clear();
    const QString path = dbPath();
    if (!QFile::exists(path)) return;

    sqlite3 *db = nullptr;
    if (sqlite3_open_v2(path.toUtf8().constData(), &db, SQLITE_OPEN_READONLY, nullptr) != SQLITE_OK) {
        if (db) sqlite3_close(db);
        return;
    }

    QVector<int> dates;
    {
        const char *sql = "SELECT date FROM daily_bars GROUP BY date HAVING COUNT(*) >= 1000 ORDER BY date DESC LIMIT 20";
        sqlite3_stmt *stmt = nullptr;
        if (sqlite3_prepare_v2(db, sql, -1, &stmt, nullptr) == SQLITE_OK) {
            while (sqlite3_step(stmt) == SQLITE_ROW) dates.append(sqlite3_column_int(stmt, 0));
            sqlite3_finalize(stmt);
        }
    }
    std::reverse(dates.begin(), dates.end());

    const char *sqlDay = "SELECT close, prev_close FROM daily_bars WHERE date=? AND prev_close > 0";
    sqlite3_stmt *stmt = nullptr;
    if (sqlite3_prepare_v2(db, sqlDay, -1, &stmt, nullptr) == SQLITE_OK) {
        for (int d : dates) {
            sqlite3_reset(stmt);
            sqlite3_bind_int(stmt, 1, d);
            QVector<double> pcts;
            pcts.reserve(5600);
            int down = 0, drop5 = 0;
            while (sqlite3_step(stmt) == SQLITE_ROW) {
                const double c = sqlite3_column_double(stmt, 0);
                const double pc = sqlite3_column_double(stmt, 1);
                const double pct = (c - pc) * 100.0 / pc;
                pcts.append(pct);
                if (c < pc) down++;
                if (pct <= -5.0) drop5++;
            }
            if (!pcts.isEmpty()) {
                std::sort(pcts.begin(), pcts.end());
                BreadthDayInfo bi;
                bi.date = d;
                bi.total = pcts.size();
                bi.down = down;
                bi.downPct = down * 100.0 / bi.total;
                bi.medianPct = pcts[pcts.size() / 2];
                bi.drop5 = drop5;
                m_breadth.append(bi);
            }
        }
        sqlite3_finalize(stmt);
    }
    sqlite3_close(db);
    update();
}

// ================= K线图左上角无框极简双进度条异动提示 =================
void HudOverlay::paintDevCard(QPainter &p, int bgAlpha, const DeviationInfo &d) const {
    const int cardW = 228;
    const int cardH = 34;
    const int x0 = 12;
    const int y0 = 68;
    const QColor lv = devLevelColor(d);

    // Subtle translucent backdrop, zero harsh border so it blends into TDX black chart
    p.fillRect(QRectF(x0, y0, cardW, cardH), QColor(0, 0, 0, qMin(165, bgAlpha)));

    auto drawSlimBar = [&](int by, const QString &lbl, double val, double maxV, const QColor &col, const QString &rightTxt) {
        QFont fLbl("PingFang SC", 9, QFont::Medium);
        p.setFont(fLbl);
        p.setPen(QColor(150, 150, 155));
        p.drawText(QRectF(x0 + 4, by, 24, 13), Qt::AlignLeft | Qt::AlignVCenter, lbl);

        const int bx = x0 + 30;
        const int bw = 88;
        p.fillRect(QRectF(bx, by + 4, bw, 5), QColor(34, 34, 38, 190));
        const double frac = qBound(0.0, val / maxV, 1.0);
        if (frac > 0.0) {
            p.fillRect(QRectF(bx, by + 4, bw * frac, 5), col);
        }

        QFont fVal("Menlo", 9, QFont::Medium);
        p.setFont(fVal);
        p.setPen(col);
        p.drawText(QRectF(bx + bw + 6, by, cardW - (bx - x0) - bw - 10, 13), Qt::AlignRight | Qt::AlignVCenter, rightTxt);
    };

    if (d.valid) {
        const QColor col10 = d.triggered10 ? QColor(255, 65, 65)
                           : (d.tomorrowZtTriggers ? QColor(255, 155, 45)
                           : (d.dev10 >= 70.0 ? QColor(235, 195, 60) : QColor(150, 165, 180)));
        const QString r10 = QString("%1% %2%3")
            .arg(d.dev10, 0, 'f', 0)
            .arg(d.price100, 0, 'f', 2)
            .arg(d.triggered10 ? "!" : (d.tomorrowZtTriggers ? "*" : ""));
        drawSlimBar(y0 + 3, "10日", d.dev10, 100.0, col10, r10);

        const QColor col30 = d.triggered30 ? QColor(255, 65, 65)
                           : (d.dev30 >= 140.0 ? QColor(255, 155, 45) : QColor(125, 130, 145));
        const QString r30 = QString("%1% %2")
            .arg(d.dev30, 0, 'f', 0)
            .arg(d.price200, 0, 'f', 2);
        drawSlimBar(y0 + 18, "30日", d.dev30, 200.0, col30, r30);
    } else {
        const QString nm = m_snap.stockName.isEmpty() ? "--" : m_snap.stockName.left(4);
        drawSlimBar(y0 + 3, "10日", 0.0, 100.0, QColor(110, 115, 125), nm);
        drawSlimBar(y0 + 18, "30日", 0.0, 200.0, QColor(95, 100, 110), "--");
    }
    Q_UNUSED(lv);
}

void HudOverlay::paintEvent(QPaintEvent *) {
    if (!m_snap.deviation.valid) return;
    QPainter p(this);
    p.setRenderHint(QPainter::Antialiasing, true);
    p.setRenderHint(QPainter::TextAntialiasing, true);
    const int bgAlpha = static_cast<int>(255 * m_opacity);
    paintDevCard(p, bgAlpha, m_snap.deviation);
}

// ============================================================================
// FloatingMenuButton: independent bottom-right 32x32 menu launcher (≡)
// ============================================================================

FloatingMenuButton::FloatingMenuButton(QWidget *parent) : QWidget(parent) {
    setWindowFlags(Qt::Window
                   | Qt::FramelessWindowHint
                   | Qt::WindowStaysOnTopHint
                   | Qt::WindowDoesNotAcceptFocus);
    setAttribute(Qt::WA_TranslucentBackground, true);
    setAttribute(Qt::WA_ShowWithoutActivating, true);
    setFocusPolicy(Qt::NoFocus);
    setCursor(Qt::PointingHandCursor);
    setToolTip("通达信伴侣功能菜单 (拖动可调整位置)");

    setFixedSize(32, 32);
    const QRect avail = QGuiApplication::primaryScreen()->availableGeometry();
    move(avail.right() - 40, avail.bottom() - 44);
}

void FloatingMenuButton::setAlwaysOnTop(bool onTop) {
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

void FloatingMenuButton::paintEvent(QPaintEvent *) {
    QPainter p(this);
    p.setRenderHint(QPainter::Antialiasing, true);
    p.setRenderHint(QPainter::TextAntialiasing, true);

    const QRectF r(1.0, 1.0, width() - 2.0, height() - 2.0);
    p.setBrush(m_hovered ? QColor(110, 10, 10, 230) : QColor(14, 14, 18, 210));
    p.setPen(QPen(m_hovered ? QColor(200, 40, 40, 230) : QColor(120, 20, 20, 200), 1.0));
    p.drawRoundedRect(r, 6.0, 6.0);

    p.setPen(m_hovered ? QColor(255, 255, 0) : QColor(220, 224, 232));
    QFont f("PingFang SC", 14, QFont::Bold);
    p.setFont(f);
    p.drawText(rect(), Qt::AlignCenter, "≡");
}

void FloatingMenuButton::mousePressEvent(QMouseEvent *event) {
    if (event->button() == Qt::RightButton) {
        emit menuRequested(mapToGlobal(QPoint(0, 0)));
        event->accept();
        return;
    }
    if (event->button() == Qt::LeftButton) {
        m_pressing = true;
        m_dragged = false;
        m_pressGlobalPos = event->globalPosition().toPoint();
        m_dragOffset = m_pressGlobalPos - frameGeometry().topLeft();
        event->accept();
        return;
    }
    QWidget::mousePressEvent(event);
}

void FloatingMenuButton::mouseMoveEvent(QMouseEvent *event) {
    if (m_pressing && (event->buttons() & Qt::LeftButton)) {
        const QPoint gp = event->globalPosition().toPoint();
        if (!m_dragged && (gp - m_pressGlobalPos).manhattanLength() > 4) {
            m_dragged = true;
        }
        if (m_dragged) {
            move(gp - m_dragOffset);
        }
        event->accept();
        return;
    }
    QWidget::mouseMoveEvent(event);
}

void FloatingMenuButton::mouseReleaseEvent(QMouseEvent *event) {
    if (event->button() == Qt::LeftButton && m_pressing) {
        m_pressing = false;
        if (!m_dragged) {
            emit menuRequested(mapToGlobal(QPoint(0, 0)));
        }
        m_dragged = false;
        event->accept();
        return;
    }
    QWidget::mouseReleaseEvent(event);
}

void FloatingMenuButton::enterEvent(QEnterEvent *event) {
    m_hovered = true;
    update();
    QWidget::enterEvent(event);
}

void FloatingMenuButton::leaveEvent(QEvent *event) {
    m_hovered = false;
    update();
    QWidget::leaveEvent(event);
}

/* Bottom 3-panel HUD removed per user preference to keep chart unobstructed;
 * only the minimalist deviation HUD card is kept above. */
#if 0
void HudOverlay::paintLegacyBottomHud(QPaintEvent *) {
    QPainter p(this);
    p.setRenderHint(QPainter::Antialiasing, true);
    p.setRenderHint(QPainter::TextAntialiasing, true);

    const int W = width();
    const int H = height();
    const int bgAlpha = static_cast<int>(255 * m_opacity);

    // Covers the 2nd (unused) Volume sub-chart (including its header line) + bottom indicator/news/status strips (~17.2%)
    const int barH = qBound(140, static_cast<int>(H * 0.172), 160);
    const int topY = H - barH;

    // 1. Native TDX pure black canvas + classic dark-red 1px borders
    p.fillRect(QRectF(0, topY, W, barH), QColor(0, 0, 0, bgAlpha));
    p.fillRect(QRectF(0, topY, W, 24), QColor(16, 0, 0, bgAlpha)); // TDX dark-red header strip

    p.setPen(QPen(QColor(135, 0, 0, bgAlpha), 1.0));
    p.drawLine(0, topY, W, topY);
    p.setPen(QPen(QColor(90, 0, 0, bgAlpha), 1.0));
    p.drawLine(0, topY + 24, W, topY + 24);
    p.drawLine(W - 1, topY, W - 1, H);

    // 3 balanced columns
    const int div1 = static_cast<int>(W * 0.44);
    const int div2 = static_cast<int>(W * 0.72);
    p.setPen(QPen(QColor(110, 0, 0, bgAlpha), 1.0));
    p.drawLine(div1, topY, div1, H);
    p.drawLine(div2, topY, div2, H);

    QFont fHdr("PingFang SC", 11, QFont::Bold);
    QFont fBig("PingFang SC", 13, QFont::Bold);
    QFont fBody("PingFang SC", 11);
    QFont fTiny("Menlo", 9);

    // ================= PANEL 1 (LEFT): 20-Day Market Breadth & Declining Stocks =================
    if (!m_breadth.isEmpty()) {
        const auto &last = m_breadth.last();
        const bool isIce = (last.down >= 4500);
        const QColor bCol = isIce ? QColor(0, 230, 0) : (last.down >= 3500 ? QColor(255, 200, 0) : QColor(255, 50, 50));
        const QString dStr = QString::number(last.date);
        const QString md = dStr.size() == 8 ? (dStr.mid(4, 2) + "-" + dStr.mid(6, 2)) : dStr;
        const QString badge = isIce ? "极端冰点" : (last.down >= 3500 ? "普跌偏弱" : "情绪活跃");

        p.setFont(fHdr);
        p.setPen(QColor(255, 255, 0));
        p.drawText(QRectF(10, topY + 2, 230, 20), Qt::AlignLeft | Qt::AlignVCenter,
                   QString("全市场每日下跌家数 (近%1日)").arg(m_breadth.size()));
        p.setPen(bCol);
        p.drawText(QRectF(230, topY + 2, div1 - 240, 20), Qt::AlignRight | Qt::AlignVCenter,
                   QString("%1 跌%2家 [%3]").arg(md).arg(last.down).arg(badge));

        // Summary metrics row
        p.setFont(fBody);
        p.setPen(QColor(210, 210, 210));
        p.drawText(QRectF(10, topY + 26, div1 - 20, 18), Qt::AlignLeft | Qt::AlignVCenter,
                   QString("下跌占比 %1%   涨跌中位 %2%3%   跌超5%: %4 家")
                       .arg(last.downPct, 0, 'f', 1)
                       .arg(last.medianPct > 0 ? "+" : "").arg(last.medianPct, 0, 'f', 2)
                       .arg(last.drop5));

        // 20-day bar chart
        const double chartL = 38.0;
        const double chartR = div1 - 12.0;
        const double chartT = topY + 48.0;
        const double chartB = H - 17.0;
        const double chartW = qMax(60.0, chartR - chartL);
        const double chartH = qMax(40.0, chartB - chartT);

        auto drawRefLine = [&](int val, const QColor &col, const QString &lbl) {
            const double y = chartB - (val / 5600.0) * chartH;
            QPen rp(col, 1.0, Qt::DashLine);
            p.setPen(rp);
            p.drawLine(QPointF(chartL, y), QPointF(chartR, y));
            p.setFont(fTiny);
            p.setPen(col);
            p.drawText(QRectF(2, y - 7, 34, 14), Qt::AlignRight | Qt::AlignVCenter, lbl);
        };
        drawRefLine(4000, QColor(140, 90, 0), "4000");
        drawRefLine(5000, QColor(0, 140, 0), "5000");

        const int cnt = m_breadth.size();
        const double slotW = chartW / cnt;
        const double bw = qMax(4.0, slotW * 0.68);
        for (int i = 0; i < cnt; ++i) {
            const auto &bi = m_breadth[i];
            const double frac = qBound(0.05, bi.down / 5600.0, 1.0);
            const double bh = frac * chartH;
            const double bx = chartL + i * slotW + (slotW - bw) * 0.5;
            const double by = chartB - bh;
            QColor bc = bi.down >= 4500 ? QColor(0, 220, 0)
                      : (bi.down >= 3500 ? QColor(235, 170, 0) : QColor(230, 50, 50));
            if (i == cnt - 1) bc = bc.lighter(115);
            p.fillRect(QRectF(bx, by, bw, bh), bc);

            if (i == 0 || i == cnt - 1 || i % 4 == 0) {
                const QString ds = QString::number(bi.date);
                const QString sMd = ds.size() == 8 ? (ds.mid(4, 2) + "/" + ds.mid(6, 2)) : ds;
                p.setFont(fTiny);
                p.setPen(i == cnt - 1 ? QColor(255, 255, 0) : QColor(130, 130, 130));
                p.drawText(QRectF(bx - 12, chartB + 2, bw + 24, 15), Qt::AlignCenter, sMd);
            }
        }
    }

    // ================= PANEL 2 (MIDDLE): Active Stock Cycle & 6-Month Position =================
    {
        const int x0 = div1 + 12;
        const int cw = div2 - div1 - 24;

        p.setFont(fHdr);
        p.setPen(QColor(255, 255, 0));
        const QString sTitle = m_snap.stockKey.isEmpty()
            ? "等待通达信切股..."
            : QString("%1 %2").arg(m_snap.stockName, m_snap.stockKey.mid(1));
        p.drawText(QRectF(x0, topY + 2, cw * 0.55, 20), Qt::AlignLeft | Qt::AlignVCenter, sTitle);

        if (!m_snap.category.isEmpty()) {
            p.setPen(QColor(0, 255, 255));
            p.drawText(QRectF(x0 + cw * 0.50, topY + 2, cw * 0.50, 20), Qt::AlignRight | Qt::AlignVCenter,
                       QString("[%1] 第%2/%3")
                           .arg(m_snap.category)
                           .arg(m_snap.activeRank > 0 ? QString::number(m_snap.activeRank) : "-")
                           .arg(m_snap.peerCount));
        }

        if (m_snap.cycle.valid) {
            const auto &cy = m_snap.cycle;
            const QString pkD = QString::number(cy.peakDate);
            const QString pkMd = pkD.size() == 8 ? (pkD.mid(4, 2) + "-" + pkD.mid(6, 2)) : pkD;
            const QString loD = QString::number(cy.lowDate);
            const QString loMd = loD.size() == 8 ? (loD.mid(4, 2) + "-" + loD.mid(6, 2)) : loD;

            p.setFont(fBig);
            p.setPen(cy.drawdownPct <= -40.0 ? QColor(0, 230, 0) : QColor(255, 215, 0));
            p.drawText(QRectF(x0, topY + 26, cw, 20), Qt::AlignLeft | Qt::AlignVCenter,
                       QString("6月高点回撤: %1%").arg(cy.drawdownPct, 0, 'f', 1));

            p.setFont(fBody);
            p.setPen(QColor(210, 210, 210));
            p.drawText(QRectF(x0, topY + 48, cw, 18), Qt::AlignLeft | Qt::AlignVCenter,
                       QString("区间高: %1 (%2)   区间低: %3 (%4)")
                           .arg(cy.peakHigh, 0, 'f', 2).arg(pkMd)
                           .arg(cy.rangeLow, 0, 'f', 2).arg(loMd));

            p.setPen(QColor(185, 185, 185));
            p.drawText(QRectF(x0, topY + 68, cw, 18), Qt::AlignLeft | Qt::AlignVCenter,
                       QString("5日: %1%2%   20日: %3%4%   距MA20: %5%6%")
                           .arg(cy.chg5dPct > 0 ? "+" : "").arg(cy.chg5dPct, 0, 'f', 1)
                           .arg(cy.chg20dPct > 0 ? "+" : "").arg(cy.chg20dPct, 0, 'f', 1)
                           .arg(cy.ma20BiasPct > 0 ? "+" : "").arg(cy.ma20BiasPct, 0, 'f', 1));

            const double gaugeY = topY + 92.0;
            const double gaugeH = 10.0;
            p.fillRect(QRectF(x0, gaugeY, cw, gaugeH), QColor(28, 28, 28));
            p.setPen(QPen(QColor(90, 0, 0), 1.0));
            p.drawRect(QRectF(x0, gaugeY, cw, gaugeH));

            double pos = 0.5;
            if (cy.peakHigh > cy.rangeLow) {
                pos = qBound(0.0, (cy.curClose - cy.rangeLow) / (cy.peakHigh - cy.rangeLow), 1.0);
            }
            p.fillRect(QRectF(x0 + 1, gaugeY + 1, (cw - 2) * pos, gaugeH - 2),
                       pos >= 0.65 ? QColor(210, 40, 40) : (pos <= 0.35 ? QColor(0, 180, 0) : QColor(210, 160, 0)));

            p.setFont(fTiny);
            p.setPen(QColor(150, 150, 150));
            p.drawText(QRectF(x0, gaugeY + 16, cw, 16), Qt::AlignLeft | Qt::AlignVCenter,
                       QString("低 %1").arg(cy.rangeLow, 0, 'f', 2));
            p.setPen(QColor(255, 255, 0));
            p.drawText(QRectF(x0, gaugeY + 16, cw, 16), Qt::AlignCenter,
                       QString("现位 %1%").arg(pos * 100.0, 0, 'f', 0));
            p.setPen(QColor(150, 150, 150));
            p.drawText(QRectF(x0, gaugeY + 16, cw, 16), Qt::AlignRight | Qt::AlignVCenter,
                       QString("高 %1").arg(cy.peakHigh, 0, 'f', 2));
        }
    }

    // ================= PANEL 3 (RIGHT): Full-Market Sector Leaders Top 5 (fallback: Watchlist Dispersion) =================
    {
        const int x0 = div2 + 12;
        const int cw = W - div2 - 22;

        const SectorLeadersInfo secInfo = m_sectorLeadersCache.value(m_snap.stockKey);
        if (secInfo.valid && !secInfo.leaders.isEmpty()) {
            const QColor bCol = secInfo.boardPct >= 0 ? QColor(255, 70, 70) : QColor(0, 230, 0);
            p.setFont(fHdr);
            p.setPen(QColor(0, 255, 255));
            const QString leftTitle = QString("板块最强·%1").arg(secInfo.boardName);
            p.drawText(QRectF(x0, topY + 2, cw * 0.68, 20), Qt::AlignLeft | Qt::AlignVCenter, leftTitle);

            p.setPen(bCol);
            p.drawText(QRectF(x0 + cw * 0.65, topY + 2, cw * 0.35, 20), Qt::AlignRight | Qt::AlignVCenter,
                       QString("%1%2%").arg(secInfo.boardPct >= 0 ? "+" : "").arg(secInfo.boardPct, 0, 'f', 2));

            const int n = qMin(5, secInfo.leaders.size());
            const double startY = topY + 28.0;
            const double rowH = qMin(22.0, (H - startY - 6.0) / qMax(1, n));
            const QString curCode = m_snap.stockKey.size() == 7 ? m_snap.stockKey.mid(1) : QString();

            for (int i = 0; i < n; ++i) {
                const double ry = startY + i * rowH;
                const auto &it = secInfo.leaders[i];
                const bool isSelf = (!curCode.isEmpty() && it.code == curCode);
                const QColor pCol = it.pct > 0 ? QColor(255, 60, 60) : (it.pct < 0 ? QColor(0, 230, 0) : QColor(220, 220, 220));

                p.setFont(fTiny);
                p.setPen(i < 2 ? QColor(255, 165, 0) : QColor(160, 160, 165));
                p.drawText(QRectF(x0, ry, 18, rowH), Qt::AlignLeft | Qt::AlignVCenter, QString::number(i + 1));

                p.setFont(fBody);
                p.setPen(isSelf ? QColor(0, 255, 255) : QColor(255, 255, 0));
                p.drawText(QRectF(x0 + 18, ry, 74, rowH), Qt::AlignLeft | Qt::AlignVCenter, it.name);

                // Right-aligned metrics: today% + 5d% / amt
                const double rightW = 114.0;
                const double barX = x0 + 94.0;
                const double barMaxW = qMax(18.0, cw - 94.0 - rightW - 6.0);
                const double barW = qBound(2.0, (qAbs(it.pct) / 20.0) * barMaxW, barMaxW);
                p.fillRect(QRectF(barX, ry + rowH * 0.30, barW, rowH * 0.40),
                           QColor(pCol.red(), pCol.green(), pCol.blue(), 175));

                p.setFont(fBody);
                p.setPen(pCol);
                p.drawText(QRectF(x0 + cw - rightW, ry, 58, rowH), Qt::AlignRight | Qt::AlignVCenter,
                           QString("%1%2%").arg(it.pct > 0 ? "+" : "").arg(it.pct, 0, 'f', 1));

                p.setFont(fTiny);
                p.setPen(QColor(0, 210, 210));
                p.drawText(QRectF(x0 + cw - 54, ry, 54, rowH), Qt::AlignRight | Qt::AlignVCenter,
                           QString("5日%1%2").arg(it.pct5d >= 0 ? "+" : "").arg(it.pct5d, 0, 'f', 0));
            }
        } else {
            p.setFont(fHdr);
            p.setPen(m_snap.avgPct >= 0 ? QColor(255, 50, 50) : QColor(0, 230, 0));
            p.drawText(QRectF(x0, topY + 2, cw, 20), Qt::AlignLeft | Qt::AlignVCenter,
                       QString("同类强弱  均%1%2%  涨%3/跌%4  板%5")
                           .arg(m_snap.avgPct > 0 ? "+" : "").arg(m_snap.avgPct, 0, 'f', 2)
                           .arg(m_snap.upCnt).arg(m_snap.downCnt).arg(m_snap.limitUpCnt));

            struct RowItem { QString tag; PeerQuote q; bool isLeader; };
            QVector<RowItem> rows;
            for (int i = 0; i < qMin(3, m_snap.topLeaders.size()); ++i) {
                rows.append({QString("领%1").arg(i + 1), m_snap.topLeaders[i], true});
            }
            for (int i = 0; i < qMin(2, m_snap.bottomLaggards.size()); ++i) {
                rows.append({QString("弱%1").arg(i + 1), m_snap.bottomLaggards[i], false});
            }

            const double startY = topY + 32.0;
            const double rowH = qMin(28.0, (H - startY - 8.0) / qMax(1, rows.size()));
            for (int i = 0; i < rows.size(); ++i) {
                const double ry = startY + i * rowH;
                const auto &it = rows[i];
                const QColor pCol = it.q.pct > 0 ? QColor(255, 50, 50) : (it.q.pct < 0 ? QColor(0, 230, 0) : QColor(220, 220, 220));

                p.setFont(fTiny);
                p.setPen(it.isLeader ? QColor(255, 80, 80) : QColor(0, 200, 0));
                p.drawText(QRectF(x0, ry, 28, rowH), Qt::AlignLeft | Qt::AlignVCenter, it.tag);

                p.setFont(fBody);
                p.setPen(QColor(255, 255, 0));
                p.drawText(QRectF(x0 + 30, ry, 86, rowH), Qt::AlignLeft | Qt::AlignVCenter, it.q.name);

                const double barX = x0 + 118;
                const double barMaxW = qMax(20.0, cw - 190.0);
                const double barW = qBound(2.0, (qAbs(it.q.pct) / 10.0) * barMaxW, barMaxW);
                p.fillRect(QRectF(barX, ry + rowH * 0.30, barW, rowH * 0.40),
                           QColor(pCol.red(), pCol.green(), pCol.blue(), 170));

                p.setPen(pCol);
                p.drawText(QRectF(x0 + cw - 68, ry, 68, rowH), Qt::AlignRight | Qt::AlignVCenter,
                           QString("%1%2%").arg(it.q.pct > 0 ? "+" : "").arg(it.q.pct, 0, 'f', 2));
            }
        }
    }

    // ================= FLOATING SEVERE DEVIATION CARD =================
    if (m_snap.deviation.valid) {
        paintDevCard(p, bgAlpha, m_snap.deviation);
    }
}
#endif

bool HudOverlay::isNoiseBoardName(const QString &name) {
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

void HudOverlay::fetchSectorLeadersIfNeeded(const QString &stockKey) {
    if (stockKey.size() != 7 || !m_nam) return;
    const qint64 nowMs = QDateTime::currentMSecsSinceEpoch();
    if (m_sectorLeadersCache.contains(stockKey)) {
        const auto &cached = m_sectorLeadersCache[stockKey];
        if (cached.valid && (nowMs - cached.fetchedMs) < 60000) {
            return;
        }
    }
    if (m_sectorLeadersInFlight.contains(stockKey)) return;
    m_sectorLeadersInFlight.insert(stockKey);

    const QString secid = toEastmoneySecid(stockKey);
    const QString url1 = QString("https://push2.eastmoney.com/api/qt/slist/get"
                                 "?fltt=2&invt=2&fields=f12,f14,f3&secid=%1&spt=3&pi=0&po=1&np=1&pz=60")
                             .arg(secid);
    QNetworkRequest req1{QUrl(url1)};
    req1.setRawHeader("User-Agent", "Mozilla/5.0");
    req1.setTransferTimeout(6000);

    QNetworkReply *r1 = m_nam->get(req1);
    connect(r1, &QNetworkReply::finished, this, [this, r1, stockKey]() {
        r1->deleteLater();
        if (r1->error() != QNetworkReply::NoError) {
            m_sectorLeadersInFlight.remove(stockKey);
            return;
        }
        QJsonDocument doc = QJsonDocument::fromJson(r1->readAll());
        QJsonArray diff = doc.object().value("data").toObject().value("diff").toArray();

        QString bestCode, bestName;
        double bestPct = -999.0;
        QString fbCode, fbName;
        double fbPct = -999.0;
        for (const QJsonValue &v : diff) {
            QJsonObject o = v.toObject();
            QString bc = o.value("f12").toString();
            QString bn = o.value("f14").toString();
            double bp = o.value("f3").toDouble(-999.0);
            if (bc.isEmpty() || bn.isEmpty()) continue;
            if (bp > fbPct) { fbPct = bp; fbCode = bc; fbName = bn; }
            if (!isNoiseBoardName(bn) && bp > bestPct) {
                bestPct = bp; bestCode = bc; bestName = bn;
            }
        }
        if (bestCode.isEmpty()) { bestCode = fbCode; bestName = fbName; bestPct = fbPct; }
        if (bestCode.isEmpty()) {
            m_sectorLeadersInFlight.remove(stockKey);
            return;
        }

        const QString url2 = QString("https://push2.eastmoney.com/api/qt/clist/get"
                                     "?pn=1&pz=12&po=1&np=1&fltt=2&invt=2&fid=f3&fs=b:%1"
                                     "&fields=f12,f14,f2,f3,f6,f109")
                                 .arg(bestCode);
        QNetworkRequest req2{QUrl(url2)};
        req2.setRawHeader("User-Agent", "Mozilla/5.0");
        req2.setTransferTimeout(6000);

        QNetworkReply *r2 = m_nam->get(req2);
        connect(r2, &QNetworkReply::finished, this, [this, r2, stockKey, bestCode, bestName, bestPct]() {
            r2->deleteLater();
            m_sectorLeadersInFlight.remove(stockKey);
            if (r2->error() != QNetworkReply::NoError) return;

            QJsonDocument doc2 = QJsonDocument::fromJson(r2->readAll());
            QJsonArray diff2 = doc2.object().value("data").toObject().value("diff").toArray();

            SectorLeadersInfo info;
            info.valid = true;
            info.boardCode = bestCode;
            info.boardName = bestName;
            info.boardPct = bestPct;
            info.fetchedMs = QDateTime::currentMSecsSinceEpoch();

            for (const QJsonValue &v : diff2) {
                QJsonObject o = v.toObject();
                QString code = o.value("f12").toString();
                QString name = o.value("f14").toString();
                if (code.isEmpty() || !o.value("f2").isDouble()) continue;
                double amt = o.value("f6").toDouble(0.0);
                if (amt <= 0.0) continue;

                SectorLeaderItem item;
                item.code = code;
                item.name = name;
                item.pct = o.value("f3").toDouble(0.0);
                item.pct5d = o.value("f109").toDouble(0.0);
                item.amtYi = amt / 1e8;
                info.leaders.append(item);
                if (info.leaders.size() >= 5) break;
            }

            if (!info.leaders.isEmpty()) {
                m_sectorLeadersCache[stockKey] = info;
                if (m_snap.stockKey == stockKey) {
                    update();
                }
            }
        });
    });
}
