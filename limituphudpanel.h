#pragma once

#include <QWidget>
#include <QLabel>
#include <QPushButton>
#include <QTableWidget>
#include <QHBoxLayout>
#include <QVBoxLayout>
#include <QNetworkAccessManager>
#include <QMap>
#include <QSet>
#include <QVector>
#include <QPoint>
#include <QDate>
#include "tdxbridge.h"
#include "hudoverlay.h"

class LimitUpHudPanel : public QWidget {
    Q_OBJECT
public:
    explicit LimitUpHudPanel(HudOverlay *devHud, QWidget *parent = nullptr);

    void setLimitUpSnapshot(const LimitUpSnapshot &snap);
    void setActiveStock(const QString &stockKey, const QString &stockName);
    void setHudOpacity(double opacity);
    void setAlwaysOnTop(bool onTop);
    void refreshDeviationBadges();
    QString selectedDate() const { return m_selectedDate; }

signals:
    void stockClicked(const QString &stockKey);
    void addToWatchlistRequested(const QString &stockKey, const QString &stockName, const QString &plateName);
    void dateChanged(const QString &dateStr); // empty = latest/today, else YYYYMMDD
    void refreshRequested();
    void hideRequested();

protected:
    void paintEvent(QPaintEvent *event) override;
    void mousePressEvent(QMouseEvent *event) override;
    void mouseMoveEvent(QMouseEvent *event) override;
    void mouseReleaseEvent(QMouseEvent *event) override;

private:
    struct EmBoardDef {
        QString code;
        QString name;
        double pct = 0.0;
    };

    struct SectorTabData {
        QString key;          // plate name or board code or "__ALL__"
        QString title;        // display name
        double boardPct = 0.0;
        bool hasBoardPct = false;
        QVector<LimitUpItem> ztItems;
        QVector<LimitUpItem> zbItems;
        int maxLbc = 0;
        int count20cm = 0;
        double topAmtYi = 0.0;
        QString topAmtName;
        QString topLbcName;
    };

    void setupUi();
    void rebuildIndex();
    void resolveActiveStockSectors();
    void fetchEmBoardsForStock(const QString &stockKey, int reqSeq);
    void fetchEmMembersForBoards(const QString &stockKey, const QVector<EmBoardDef> &boards, int reqSeq);
    void finalizeSectorTabs(const QString &stockKey, const QVector<EmBoardDef> &boards);
    void rebuildTabBar();
    void rebuildTable();
    void applyCollapsedState();
    void showDateMenu();
    void onTableContextMenu(const QPoint &pos);

    static bool isNoiseBoardName(const QString &name);
    static QString toEastmoneySecid(const QString &stockKey);
    static bool is20cmCode(const QString &code);
    static void sortSectorItems(QVector<LimitUpItem> &items);

    HudOverlay *m_devHud = nullptr;
    QNetworkAccessManager *m_nam = nullptr;

    LimitUpSnapshot m_snap;
    QMap<QString, LimitUpItem> m_ztByCode;
    QMap<QString, LimitUpItem> m_zbByCode;
    QMap<QString, QVector<LimitUpItem>> m_ztByPlate;
    QMap<QString, QVector<LimitUpItem>> m_zbByPlate;

    // Async caches (10-min TTL)
    struct CachedBoards {
        qint64 fetchedMs = 0;
        QVector<EmBoardDef> boards;
    };
    struct CachedMembers {
        qint64 fetchedMs = 0;
        QSet<QString> codes;
    };
    QMap<QString, CachedBoards> m_stockBoardsCache;
    QMap<QString, CachedMembers> m_boardMembersCache;

    QString m_activeStockKey;
    QString m_activeStockName;
    QString m_selectedDate; // empty = today/latest
    int m_reqSeq = 0;

    QVector<SectorTabData> m_tabs;
    int m_activeTabIdx = 0;
    bool m_locked = false;
    bool m_internalClickPending = false;
    bool m_collapsed = false;
    double m_opacity = 0.92;

    // Drag state
    bool m_dragging = false;
    QPoint m_dragOffset;

    // UI widgets
    QWidget *m_headerWidget = nullptr;
    QHBoxLayout *m_tabLayout = nullptr;
    QPushButton *m_btnLock = nullptr;
    QPushButton *m_btnDate = nullptr;
    QPushButton *m_btnCollapse = nullptr;
    QPushButton *m_btnClose = nullptr;
    QLabel *m_summaryLbl = nullptr;
    QTableWidget *m_table = nullptr;
};
