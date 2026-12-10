#include "TradeWindow.h"

#include <QApplication>

int main(int argc, char *argv[]) {
    QApplication app(argc, argv);
    app.setApplicationName("TDX Trade");
    TradeWindow w;
    w.show();
    return app.exec();
}
