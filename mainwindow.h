#pragma once

#include <QMainWindow>
#include <QLabel>
#include <QPushButton>
#include <QTableWidget>
#include <QTimer>
#include <QMap>
#include <QPoint>
#include <QNetworkAccessManager>
#include "tdxbridge.h"
#include "hudoverlay.h"
#include "limituphudpanel.h"
#include "macwindowhelper.h"

class MainWindow : public QMainWindow {
    Q_OBJECT
public:
    explicit MainWindow(QWidget *parent = nullptr);

protected:
    bool eventFilter(QObject *obj, QEvent *event) override;
    void mousePressEvent(QMouseEvent *event) override;
    void mouseMoveEvent(QMouseEvent *event) override;
    void mouseReleaseEvent(QMouseEvent *event) override;
    void showEvent(QShowEvent *event) override;
    void hideEvent(QHideEvent *event) override;
    void changeEvent(QEvent *event) override;
    void closeEvent(QCloseEvent *event) override;

private slots:
    void onActiveStockDetected(const QString &stockKey, const QString &stockName);
    void onQuotesBatchReady(int requestToken, const QMap<QString, PeerQuote> &quotes);
    void onLimitUpSnapshotReady(const LimitUpSnapshot &snap);
    void onToggleLimitUpMode(bool checked);
    void onRefreshPeers();
    void onRefreshAllWatchlist();
    void onForceSyncCache();
    void onToggleAlwaysOnTop(bool checked);
    void onToggleFrameless(bool checked);
    void onToggleHud(bool checked);
    void onTableContextMenu(const QPoint &pos);
    void showCapsuleMenu(const QPoint &globalPos);

private:
    void setupUi();
    void applyTdxClassicTheme();
    void applyWindowFlags();
    void syncVisibilityWithTdxForeground();
    void updateViewStateLabel();
    void displayCategory(const QString &category);
    void rebuildPeerTable();
    void rebuildLimitUpTable();
    void updateLimitUpReasonBar(const QString &stockKey);
    void setLimitUpView(const QString &view);
    void applyLimitUpWidth(bool expand);
    void switchToPeer(const QString &peerKey);

    struct HotBoardInfo {
        QString code;
        QString name;
        double pct = 0.0;
    };
    struct HotPeerItem {
        QString key;
        QString code;
        QString name;
        double price = 0.0;
        double pct = 0.0;
        double pct5d = 0.0;
        double amtYi = 0.0;
    };
    void showHotSectorFallback(const QString &stockKey);
    void fetchHotPeersForBoard(const HotBoardInfo &board);
    void rebuildHotFallbackTable();
    void cycleHotFallbackBoard();
    void addStockToWatchlistWithCategory(const QString &stockKey, const QString &stockName, const QString &category);
    static bool isNoiseHotBoard(const QString &name);
    static QString codeToTdxKey(const QString &code);

    TdxBridge *m_bridge = nullptr;
    QNetworkAccessManager *m_hotNam = nullptr;
    HudOverlay *m_hud = nullptr;
    LimitUpHudPanel *m_limitUpHud = nullptr;
    FloatingMenuButton *m_floatBtn = nullptr;
    MacForegroundWatcher *m_fgWatcher = nullptr;
    QTimer *m_autoTimer = nullptr;
    QTimer *m_watchlistQuoteTimer = nullptr;
    QTimer *m_limitUpTimer = nullptr;

    QString m_activeStockKey;
    QString m_selfSwitchedKey;
    QString m_curCategory;
    int m_quoteReqToken = 0;
    QMap<QString, PeerQuote> m_peerQuotes;

    bool m_limitUpMode = false;
    QString m_limitUpPool = "plate"; // "plate" | "lbc" | "zb" | "dt"
    QString m_limitUpPlateFilter;    // empty = all plates
    int m_savedNormalWidth = 172;
    LimitUpSnapshot m_limitUpSnap;

    // Auto hot-sector fallback when viewing a non-watchlist stock (watchlist always takes priority)
    bool m_hotFallbackActive = false;
    QString m_hotSourceKey;
    QVector<HotBoardInfo> m_hotBoards;
    int m_hotBoardIdx = 0;
    QVector<HotPeerItem> m_hotPeers;
    int m_hotReqSeq = 0;
    QMap<QString, QVector<HotBoardInfo>> m_hotBoardsCache;

    bool m_followEnabled = true;
    bool m_lockCategory = false;
    bool m_alwaysOnTop = true;
    bool m_frameless = false;
    bool m_hudEnabled = true;
    bool m_limitUpHudEnabled = false;
    bool m_drawerOpen = false;
    bool m_quitting = false;
    bool m_tdxFrontmost = true;
    bool m_tdxInKlineView = false;
    QString m_tdxViewLabel = "检测中";
    QString m_tdxRawBracket;

    // Frameless drag state
    bool m_dragging = false;
    QPoint m_dragOffset;

    QWidget *m_headerBar = nullptr;
    QLabel *m_stockTitleLbl = nullptr;
    QLabel *m_categoryLbl = nullptr;
    QLabel *m_statLbl = nullptr;
    QLabel *m_viewStateLbl = nullptr;
    QLabel *m_statusLbl = nullptr;

    QPushButton *m_btnFollow = nullptr;
    QPushButton *m_btnLock = nullptr;
    QPushButton *m_btnOnTop = nullptr;
    QPushButton *m_btnFrameless = nullptr;
    QPushButton *m_btnHud = nullptr;
    QPushButton *m_btnLimitUp = nullptr;
    QWidget *m_limitUpBar = nullptr;
    QPushButton *m_btnLuPlate = nullptr;
    QPushButton *m_btnLuLbc = nullptr;
    QPushButton *m_btnLuZb = nullptr;
    QPushButton *m_btnLuDt = nullptr;
    QLabel *m_reasonBar = nullptr;
    QTableWidget *m_peerTable = nullptr;
};
