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
    void onToggleStrongMode(bool checked);
    void onCycleStrongBoard();
    void onCycleStrongSort();
    void onRefreshPeers();
    void onForceSyncCache();
    void onToggleAlwaysOnTop(bool checked);
    void onToggleFrameless(bool checked);
    void onToggleHud(bool checked);
    void onTableContextMenu(const QPoint &pos);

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

    struct StrongBoardInfo {
        QString code;
        QString name;
        double pct = 0.0;
    };
    struct StrongPeerItem {
        QString key;   // "1603324" / "0002579"
        QString code;  // "603324"
        QString name;
        double price = 0.0;
        double pct = 0.0;
        double pct5d = 0.0;
        double amtYi = 0.0;
    };
    void fetchStrongBoardsForStock(const QString &stockKey, bool forceRefresh = false);
    void fetchStrongPeersForBoard(const StrongBoardInfo &board);
    void rebuildStrongPeersTable();
    static bool isNoiseBoard(const QString &name);
    static QString toTdxKey(const QString &code);
    static QString strongSortLabel(int mode);

    TdxBridge *m_bridge = nullptr;
    QNetworkAccessManager *m_strongNam = nullptr;
    HudOverlay *m_hud = nullptr;
    MacForegroundWatcher *m_fgWatcher = nullptr;
    QTimer *m_autoTimer = nullptr;
    QTimer *m_limitUpTimer = nullptr;

    QString m_activeStockKey;
    QString m_selfSwitchedKey;
    QString m_curCategory;
    int m_quoteReqToken = 0;
    QMap<QString, PeerQuote> m_peerQuotes;

    bool m_limitUpMode = false;
    QString m_limitUpPool = "plate"; // "plate" | "lbc" | "zb" | "dt"
    QString m_limitUpPlateFilter;    // empty = all plates
    int m_savedNormalWidth = 220;
    LimitUpSnapshot m_limitUpSnap;

    bool m_strongMode = false;
    QString m_strongSourceKey;
    QVector<StrongBoardInfo> m_strongBoards;
    int m_strongBoardIdx = 0;
    int m_strongSortMode = 0; // 0=今日涨幅(f3), 1=5日涨幅(f109), 2=成交额中军(f6)
    QVector<StrongPeerItem> m_strongPeers;
    int m_strongReqSeq = 0;
    QMap<QString, QVector<StrongBoardInfo>> m_strongBoardsCache;

    bool m_followEnabled = true;
    bool m_lockCategory = false;
    bool m_alwaysOnTop = true;
    bool m_frameless = false;
    bool m_hudEnabled = true;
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
    QPushButton *m_btnStrong = nullptr;
    QWidget *m_strongBar = nullptr;
    QPushButton *m_btnStrongBoard = nullptr;
    QPushButton *m_btnStrongSort = nullptr;
    QWidget *m_limitUpBar = nullptr;
    QPushButton *m_btnLuPlate = nullptr;
    QPushButton *m_btnLuLbc = nullptr;
    QPushButton *m_btnLuZb = nullptr;
    QPushButton *m_btnLuDt = nullptr;
    QLabel *m_reasonBar = nullptr;
    QTableWidget *m_peerTable = nullptr;
};
