#pragma once

#include <QCheckBox>
#include <QDoubleSpinBox>
#include <QJsonObject>
#include <QLabel>
#include <QLineEdit>
#include <QMainWindow>
#include <QProcess>
#include <QPushButton>
#include <QSpinBox>
#include <QTextEdit>
#include <QTimer>

class TradeWindow : public QMainWindow {
    Q_OBJECT
public:
    explicit TradeWindow(QWidget *parent = nullptr);
    ~TradeWindow() override;

private slots:
    void onRpcReadyRead();
    void onRpcFinished(int exitCode, QProcess::ExitStatus status);
    void onQueryQuote();
    void onBuyClicked();
    void onSellClicked();
    void onCancelClicked(const QStringList &brokers);
    void onDoctorClicked();
    void onLoginClicked();
    void onTileClicked();
    void onFundsClicked();
    void onSettingsClicked();
    void updateEstAmount();

private:
    void setupUi();
    void applyDarkTheme();
    void startBackend();
    QString sendRpc(const QJsonObject &req);
    void handleRpcResponse(const QJsonObject &obj);
    void submitOrder(const QString &side);
    QStringList selectedBrokers() const;
    void appendLog(const QString &html);
    void setBusy(bool busy, const QString &statusText = QString());

    QProcess *proc_ = nullptr;
    QByteArray stdoutBuf_;
    int reqSeq_ = 0;
    QTimer *quoteDebounce_ = nullptr;

    // Current quote state
    QString curCode_;
    QString curName_;
    double curNow_ = 0.0;
    double curLimitUp_ = 0.0;
    double curLimitDown_ = 0.0;

    // Status bar widgets
    QLabel *connBadge_ = nullptr;
    QLabel *gtjaBadge_ = nullptr;
    QLabel *gsBadge_ = nullptr;
    QLabel *busyLabel_ = nullptr;

    // Order form widgets
    QLineEdit *symbolEdit_ = nullptr;
    QLabel *quoteTitleLbl_ = nullptr;
    QLabel *quoteNowLbl_ = nullptr;
    QLabel *quoteUpLbl_ = nullptr;
    QLabel *quoteDownLbl_ = nullptr;

    QDoubleSpinBox *priceSpin_ = nullptr;
    QSpinBox *qtySpin_ = nullptr;
    QLabel *estAmountLbl_ = nullptr;

    QCheckBox *chkGtja_ = nullptr;
    QCheckBox *chkGs_ = nullptr;
    QCheckBox *chkPrefill_ = nullptr;
    QCheckBox *chkNoDialog_ = nullptr;

    QPushButton *buyBtn_ = nullptr;
    QPushButton *sellBtn_ = nullptr;
    QPushButton *cancelAllBtn_ = nullptr;
    QPushButton *cancelGtjaBtn_ = nullptr;
    QPushButton *cancelGsBtn_ = nullptr;

    QTextEdit *logView_ = nullptr;
};
