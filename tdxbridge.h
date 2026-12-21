#pragma once

#include <QObject>
#include <QNetworkAccessManager>
#include <QTimer>
#include <QMap>
#include <QVector>
#include <QStringList>

struct PeerQuote {
    QString key;
    QString name;
    double price = 0.0;
    double pct = 0.0;
    double amount = 0.0; // 万元
    int tradeDate = 0;   // YYYYMMDD from Tencent quote
};

struct LimitUpItem {
    QString key;          // 7-char TDX key, e.g. 0000158
    QString code;         // 6-char code
    QString name;
    QString boardLabel;   // 首板 / 5板 / 11天6板
    int lbc = 1;
    double price = 0.0;
    double pct = 0.0;
    double amountYi = 0.0;
    double fundYi = 0.0;
    double fundDeltaPct = 0.0;
    double hs = 0.0;      // 换手率 %
    QString sealAlert;    // "drop" | "surge" | ""
    QString firstTime;    // HH:MM:SS
    int zbc = 0;          // 炸板次数 or 连续跌停天数
    QString plate;
    QStringList otherPlates;
    QString reason;
};

struct LimitUpSnapshot {
    QString updatedAt;
    QString tradeDate;
    int ztCount = 0;
    int zbCount = 0;
    int dtCount = 0;
    double sealRate = 0.0;
    int maxLbc = 0;
    double totalAmtYi = 0.0;
    bool fromHub = false;
    QStringList topPlates; // "题材名 (N)"
    QVector<LimitUpItem> ztList;
    QVector<LimitUpItem> zbList;
    QVector<LimitUpItem> dtList;
};

class TdxBridge : public QObject {
    Q_OBJECT
public:
    explicit TdxBridge(QObject *parent = nullptr);
    ~TdxBridge() override = default;

    // Load zxg.blk + tnf name dictionary via Go Agent HTTP API (or local cache)
    bool loadWatchlistCategories(bool forceSyncFromVm, QString &errMsg);

    // Start 300ms HTTP polling against http://<VM_IP>:19876/status (ZERO Windows terminals!)
    bool startWatcher(QString &errMsg);

    // Switch Tongdaxin chart via http://<VM_IP>:19876/switch?key=0002242
    void switchTdxStock(const QString &stockKey);

    // Category queries & editing
    QString categoryForStock(const QString &stockKey) const;
    QStringList peersInCategory(const QString &category) const;
    QStringList allCategories() const;
    void setStockCategory(const QString &stockKey, const QString &newCategory);
    bool addToWatchlist(const QString &stockKey, const QString &stockName, const QString &category, QString &errMsg);

    // Name <-> key
    QString stockName(const QString &stockKey) const;
    QString resolveStockKeyByName(const QString &name) const;
    bool isInWatchlist(const QString &stockKey) const { return m_zxgKeys.contains(stockKey); }
    int watchlistCount() const { return m_zxgKeys.size(); }
    QStringList watchlistKeys() const { return m_zxgKeys; }
    QString vmIp() const { return m_vmIp; }

    // Fetch live quotes for a list of 7-char stock keys
    void fetchQuotes(const QStringList &keys, int requestToken);

    // Fetch real-time or historical limit-up / broken / limit-down snapshot (prefers local tdx-hub for today, falls back to Eastmoney)
    void fetchLimitUpSnapshot(const QString &hubUrl = QStringLiteral("http://127.0.0.1:18900/api/limit-up"),
                              const QString &dateStr = QString());

signals:
    void activeStockDetected(const QString &stockKey, const QString &stockName);
    void viewStateChanged(bool isKlineView, const QString &viewLabel, const QString &rawBracket);
    void quotesBatchReady(int requestToken, const QMap<QString, PeerQuote> &quotes);
    void limitUpSnapshotReady(const LimitUpSnapshot &snap);
    void statusMessage(const QString &msg);

private:
    void fetchLimitUpFallbackEastmoney(const QString &dateStr = QString(), int backtrackLeft = 4);
    static QString codeToTdxKey(const QString &code);
    bool detectVmIp();
    bool syncFilesViaHttp(const QString &cacheDir, QString &errMsg);
    void pollAgentStatus();
    void parseTnfFile(const QString &path, const QString &mktPrefix);
    void loadCustomCategories();
    void saveCustomCategories() const;
    static QString autoClassify(const QString &code, const QString &name);

    static QString gbkToUtf8(const QByteArray &gbk);
    static QString toTencentSymbol(const QString &key);

    QNetworkAccessManager *m_nam = nullptr;
    QTimer *m_pollTimer = nullptr;
    QString m_vmIp;
    QString m_lastStockName;
    QString m_lastRawTitle;
    bool m_hasViewState = false;
    bool m_lastIsKline = false;
    QString m_lastViewLabel;
    bool m_pollInFlight = false;
    int m_failCount = 0;

    QStringList m_zxgKeys;
    QMap<QString, QString> m_keyToName;
    QMap<QString, QString> m_nameToKey;
    QMap<QString, QString> m_stockToCat;
};
