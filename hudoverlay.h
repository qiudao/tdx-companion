#pragma once

#include <QWidget>
#include <QString>
#include <QVector>
#include <QMap>
#include <QSet>
#include <QNetworkAccessManager>
#include <QDateTime>
#include "tdxbridge.h"

struct StockCycleInfo {
    bool valid = false;
    double peakHigh = 0.0;
    int peakDate = 0;
    double rangeLow = 0.0;
    int lowDate = 0;
    double curClose = 0.0;
    double drawdownPct = 0.0;
    double chg5dPct = 0.0;
    double chg20dPct = 0.0;
    double ma20BiasPct = 0.0;
};

struct DeviationInfo {
    bool valid = false;
    int date = 0;
    double close = 0.0;
    double ztRatio = 0.10;
    QString boardName;
    QString indexName;

    double dev10 = 0.0;
    int n10 = 0;
    int baseDate10 = 0;
    double baseClose10 = 0.0;
    bool triggered10 = false;

    double price100 = 0.0;        // 今日10日100%临界价
    double tomorrow100 = 0.0;     // 明日10日100%临界价 (假设指数不变)
    double day2_100 = 0.0;        // 后日10日100%临界价 (假设指数不变)
    double tomorrowZtPrice = 0.0; // 明日涨停价
    bool tomorrowZtTriggers = false;

    double dev30 = 0.0;
    int n30 = 0;
    bool triggered30 = false;
    double price200 = 0.0;
    double tomorrow200 = 0.0;
};

struct BreadthDayInfo {
    int date = 0;
    int total = 0;
    int down = 0;
    double downPct = 0.0;
    double medianPct = 0.0;
    int drop5 = 0;
};

struct HudSnapshot {
    QString stockKey;
    QString stockName;
    QString category;
    int activeRank = -1;
    int peerCount = 0;
    double avgPct = 0.0;
    int upCnt = 0;
    int downCnt = 0;
    int limitUpCnt = 0;
    QVector<PeerQuote> topLeaders;     // Top 3 peers
    QVector<PeerQuote> bottomLaggards; // Bottom 2 peers
    StockCycleInfo cycle;
    DeviationInfo deviation;
};

struct DailyBarLite {
    int date = 0;
    double close = 0.0;
};

struct SectorLeaderItem {
    QString code;
    QString name;
    double pct = 0.0;
    double pct5d = 0.0;
    double amtYi = 0.0;
};

struct SectorLeadersInfo {
    bool valid = false;
    QString boardCode;
    QString boardName;
    double boardPct = 0.0;
    qint64 fetchedMs = 0;
    QVector<SectorLeaderItem> leaders;
};

class HudOverlay : public QWidget {
    Q_OBJECT
public:
    explicit HudOverlay(QWidget *parent = nullptr);

    void setAgentVmIp(const QString &vmIp);
    void updateSnapshot(const HudSnapshot &snap);
    void reloadMarketBreadth();
    StockCycleInfo queryStockCycle(const QString &stockKey) const;

    void requestDeviations(const QStringList &stockKeys);
    void prewarmWatchlist(const QStringList &stockKeys);
    void updateLiveQuotes(const QMap<QString, PeerQuote> &quotes);
    DeviationInfo cachedDeviation(const QString &stockKey) const;

    void cycleOpacity();
    double hudOpacity() const { return m_opacity; }
    QString opacityLabel() const;

    void setAlwaysOnTop(bool onTop);

signals:
    void deviationUpdated(const QString &stockKey);

protected:
    void paintEvent(QPaintEvent *event) override;

private:
    QString dbPath() const;
    static QString toTencentSymbol(const QString &key);
    static QString toEastmoneySecid(const QString &key);
    int latestLiveTradeDate() const;
    bool isBarsCacheStale(const QString &key, const QVector<DailyBarLite> &bars) const;
    void fetchIndexBarsIfNeeded();
    void fetchLiveIndexQuotes();
    void fetchStockBarsForDeviation(const QString &stockKey);
    void fetchEastmoneyBarsForKey(const QString &key, bool isIndex, bool fromPrewarm = false);
    void fetchTdxFallbackBarsForKey(const QString &key, bool isIndex);
    void pumpPrewarmQueue();
    void recomputePendingStocks();
    void recomputeCachedStocks(const QStringList &keys);
    DeviationInfo computeDeviation(const QString &stockKey, const QVector<DailyBarLite> &stkBars) const;

    void paintDevCard(QPainter &p, int bgAlpha, const DeviationInfo &d) const;
    void fetchSectorLeadersIfNeeded(const QString &stockKey);
    static bool isNoiseBoardName(const QString &name);

    QNetworkAccessManager *m_nam = nullptr;
    QString m_agentBaseUrl;

    HudSnapshot m_snap;
    QVector<BreadthDayInfo> m_breadth; // last 20 trading days
    double m_opacity = 1.0;
    int m_opacityIdx = 2; // 0=半透(0.75), 1=微透(0.90), 2=原生不透明(1.0)

    QMap<QString, QVector<DailyBarLite>> m_indexBars;
    QMap<QString, DailyBarLite> m_liveIndexQuotes;
    QMap<QString, DailyBarLite> m_liveStockQuotes;
    QMap<QString, QVector<DailyBarLite>> m_stockBarsCache;
    QMap<QString, int> m_barsFetchedTradeDate;
    QMap<QString, DeviationInfo> m_devCache;
    QSet<QString> m_inFlight;
    QSet<QString> m_emBackfillInFlight;
    QSet<QString> m_pendingCompute;
    QStringList m_prewarmQueue;
    int m_prewarmActive = 0;
    bool m_liveIndexInFlight = false;
    qint64 m_lastLiveIndexMs = 0;

    QMap<QString, SectorLeadersInfo> m_sectorLeadersCache;
    QSet<QString> m_sectorLeadersInFlight;
};

// Independent bottom-right floating extensible menu button (≡, 32x32, draggable)
class FloatingMenuButton : public QWidget {
    Q_OBJECT
public:
    explicit FloatingMenuButton(QWidget *parent = nullptr);
    void setAlwaysOnTop(bool onTop);

signals:
    void menuRequested(const QPoint &anchorTopLeft);

protected:
    void paintEvent(QPaintEvent *event) override;
    void mousePressEvent(QMouseEvent *event) override;
    void mouseMoveEvent(QMouseEvent *event) override;
    void mouseReleaseEvent(QMouseEvent *event) override;
    void enterEvent(QEnterEvent *event) override;
    void leaveEvent(QEvent *event) override;

private:
    bool m_hovered = false;
    bool m_pressing = false;
    bool m_dragged = false;
    QPoint m_pressGlobalPos;
    QPoint m_dragOffset;
};
