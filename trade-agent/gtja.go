//go:build windows

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Persistent PowerShell + UIA worker for GTJA (jy.exe):
// Eliminates ~2s cold-start PowerShell + Add-Type C# compilation per call,
// and caches relative UIA coordinates per window size for sub-500ms order/cancel.

type gtjaWorker struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	ready  bool
}

var gtjaW = &gtjaWorker{}

const gtjaWorkerScript = `
[Console]::InputEncoding = [System.Text.Encoding]::UTF8
[Console]::OutputEncoding = [System.Text.Encoding]::UTF8
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName UIAutomationClient
Add-Type -AssemblyName UIAutomationTypes
Add-Type -AssemblyName System.Windows.Forms

$code = @"
using System; using System.Threading; using System.Runtime.InteropServices;
public class GTJAUtil {
  [DllImport("user32.dll")] public static extern bool SetProcessDPIAware();
  [DllImport("user32.dll")] public static extern bool SetForegroundWindow(IntPtr h);
  [DllImport("user32.dll")] public static extern bool BringWindowToTop(IntPtr h);
  [DllImport("user32.dll")] public static extern bool ShowWindow(IntPtr h, int n);
  [DllImport("user32.dll")] public static extern bool IsIconic(IntPtr h);
  [DllImport("user32.dll")] public static extern void keybd_event(byte bVk, byte bScan, uint dwFlags, UIntPtr dwExtraInfo);
  [DllImport("user32.dll")] public static extern bool SetCursorPos(int x, int y);
  [DllImport("user32.dll")] public static extern void mouse_event(uint f, uint dx, uint dy, uint d, UIntPtr e);
  public static void Focus(IntPtr h) {
    SetProcessDPIAware();
    if (IsIconic(h)) { ShowWindow(h, 9); Thread.Sleep(80); }
    keybd_event(0x12, 0, 0, UIntPtr.Zero); keybd_event(0x12, 0, 2, UIntPtr.Zero);
    BringWindowToTop(h); SetForegroundWindow(h);
    Thread.Sleep(25);
  }
  public static void ClickAt(int x, int y) {
    SetCursorPos(x, y); Thread.Sleep(10);
    mouse_event(2, 0, 0, 0, UIntPtr.Zero); Thread.Sleep(10); mouse_event(4, 0, 0, 0, UIntPtr.Zero);
    Thread.Sleep(22);
  }
}
"@
Add-Type $code
[GTJAUtil]::SetProcessDPIAware() | Out-Null

# Coordinate cache keyed by window dimensions "WxH"
$script:navCache = @{}
$script:formCache = @{}
$script:cancelCache = @{}
$script:currentTab = ""
$script:cacheDim = ""

function Reset-CacheIfResized($wr) {
  $dim = "$([int]$wr.Width)x$([int]$wr.Height)"
  if ($script:cacheDim -ne $dim) {
    $script:navCache = @{}
    $script:formCache = @{}
    $script:cancelCache = @{}
    $script:currentTab = ""
    $script:cacheDim = $dim
  }
}

function Get-GTJAProc {
  Get-Process -Name jy -EA SilentlyContinue | Where-Object { $_.MainWindowHandle -ne 0 } | Select-Object -First 1
}

function Read-GTJASummary($root) {
  $all = $root.FindAll([System.Windows.Automation.TreeScope]::Descendants, [System.Windows.Automation.Condition]::TrueCondition)
  $summary = [ordered]@{}
  $texts = @()
  foreach ($it in $all) {
    $ct = $it.Current.ControlType.ProgrammaticName.Replace("ControlType.","")
    $nm = $it.Current.Name
    if ($nm -eq "") { continue }
    if ($ct -eq "Text" -and ($nm -match "总资产|可用|持仓|资金|可买|可卖|两融|普通买入|普通卖出|委托撤单|撤单|价格|数量|代码|跌停|涨停")) {
      $texts += $nm
    }
    if ($ct -eq "Button" -and ($nm -match "普通买入|普通卖出|撤单|全撤")) {
      $summary["submit_button"] = $nm
    }
  }
  $summary["texts"] = $texts
  return $summary
}

function Click-GTJANav($root, $wr, $label, $fk) {
  Reset-CacheIfResized $wr
  if ($script:navCache.ContainsKey($label)) {
    $rel = $script:navCache[$label]
    [GTJAUtil]::ClickAt([int]($wr.X + $rel.rx), [int]($wr.Y + $rel.ry))
    return $true
  }
  $cond = New-Object System.Windows.Automation.PropertyCondition([System.Windows.Automation.AutomationElement]::ControlTypeProperty, [System.Windows.Automation.ControlType]::TreeItem)
  $items = $root.FindAll([System.Windows.Automation.TreeScope]::Descendants, $cond)
  foreach ($ni in $items) {
    if ($ni.Current.Name -eq $label) {
      $nr = $ni.Current.BoundingRectangle
      if ($nr.Width -gt 0 -and $nr.Height -gt 0) {
        $rx = [int](($nr.X - $wr.X) + $nr.Width / 2)
        $ry = [int](($nr.Y - $wr.Y) + $nr.Height / 2)
        $script:navCache[$label] = @{rx=$rx; ry=$ry}
        [GTJAUtil]::ClickAt([int]($wr.X + $rx), [int]($wr.Y + $ry))
        return $true
      }
    }
  }
  if ($fk -ne "") { [System.Windows.Forms.SendKeys]::SendWait($fk) }
  return $false
}

function Confirm-GTJADialogs($pidInt, $maxDialogs, $firstWaitTries) {
  if (-not $firstWaitTries -or $firstWaitTries -le 0) { $firstWaitTries = 16 }
  $dialogs = @()
  $desktop = [System.Windows.Automation.AutomationElement]::RootElement
  $pidCond = New-Object System.Windows.Automation.PropertyCondition([System.Windows.Automation.AutomationElement]::ProcessIdProperty, $pidInt)
  for ($di = 0; $di -lt $maxDialogs; $di++) {
    $hitWin = $null
    $maxTries = if ($di -eq 0) { $firstWaitTries } else { 10 }
    for ($try = 0; $try -lt $maxTries; $try++) {
      $wins = $desktop.FindAll([System.Windows.Automation.TreeScope]::Children, $pidCond)
      foreach ($w in $wins) {
        $wn = $w.Current.Name
        if ($wn -match "委托|撤单|提示|确认|CTradeMessageBox|富易|^jy$") {
          $hitWin = $w
          break
        }
      }
      if ($hitWin) { break }
      Start-Sleep -Milliseconds 25
    }
    if (-not $hitWin) { break }
    $wn = $hitWin.Current.Name
    $wr = $hitWin.Current.BoundingRectangle
    $dialogs += @{title=$wn; texts=@()}
    try { $hitWin.SetFocus() } catch {}
    Start-Sleep -Milliseconds 15
    [System.Windows.Forms.SendKeys]::SendWait("{ENTER}")
    Start-Sleep -Milliseconds 65
    # Verify modal actually closed; Qt CTradeMessageBox/富易 often requires clicking confirm button
    $still = $desktop.FindAll([System.Windows.Automation.TreeScope]::Children, $pidCond) | Where-Object { $_.Current.Name -eq $wn }
    if ($still -and $wr.Width -gt 200 -and $wr.Height -gt 120) {
      if ($wn -eq "富易" -or $wn -eq "jy") {
        [GTJAUtil]::ClickAt([int]($wr.X + $wr.Width - 55), [int]($wr.Y + $wr.Height - 25))
      } else {
        [GTJAUtil]::ClickAt([int]($wr.X + $wr.Width / 2), [int]($wr.Y + $wr.Height - 28))
      }
      Start-Sleep -Milliseconds 60
    }
  }
  return $dialogs
}

function Set-GTJACachedSpin($elem, $fallbackX, $fallbackY, $valStr) {
  # Fast path (~3ms, zero UIA tree walk!): ValuePattern on cached QDoubleSpinBox element
  if ($elem) {
    try {
      $vp = $null
      if ($elem.TryGetCurrentPattern([System.Windows.Automation.ValuePattern]::Pattern, [ref]$vp)) {
        $vp.SetValue($valStr)
        Start-Sleep -Milliseconds 25
        return
      }
    } catch {}
  }
  [GTJAUtil]::ClickAt($fallbackX, $fallbackY)
  [System.Windows.Forms.SendKeys]::SendWait("^a{BACKSPACE}$valStr{TAB}")
  Start-Sleep -Milliseconds 35
}

function Fill-GTJAPriceQtyAndSubmit($root, $wr, $fc, $req, $pidInt) {
  $priceX = if ($fc.priceRX -gt 0) { [int]($wr.X + $fc.priceRX) } else { [int]($wr.X + $fc.inputRX - 10) }
  $qtyX   = if ($fc.qtyRX -gt 0)   { [int]($wr.X + $fc.qtyRX) }   else { [int]($wr.X + $fc.inputRX - 10) }

  if ($req.price -ne "" -and $fc.priceRY -gt 0) {
    Set-GTJACachedSpin $fc.priceSpin $priceX ([int]($wr.Y + $fc.priceRY)) $req.price
  }
  if ($req.qty -ne "" -and $fc.qtyRY -gt 0) {
    Set-GTJACachedSpin $fc.qtySpin $qtyX ([int]($wr.Y + $fc.qtyRY)) $req.qty
  }

  $submitted = $false
  $dialogs = @()
  if ($req.do_submit -eq $true -and $fc.subRX -gt 0) {
    [GTJAUtil]::ClickAt([int]($wr.X + $fc.subRX), [int]($wr.Y + $fc.subRY))
    $submitted = $true
    if ($req.confirm_dialog -eq $true) {
      $dialogs = Confirm-GTJADialogs $pidInt 2 16
    }
  }
  return @{ok=$true; submitted=$submitted; dialogs=$dialogs; err=""}
}

function Handle-Req($req) {
  $op = $req.op
  $p = Get-GTJAProc
  if (-not $p) {
    return @{ok=$true; online=$false; broker="gtja"; pid=0; err="gtja jy.exe not found"}
  }
  $root = [System.Windows.Automation.AutomationElement]::FromHandle($p.MainWindowHandle)
  $wr = $root.Current.BoundingRectangle

  if ($op -eq "health") {
    $sum = Read-GTJASummary $root
    return @{ok=$true; online=$true; broker="gtja"; pid=$p.Id; title=$p.MainWindowTitle; hwnd=[int64]$p.MainWindowHandle; summary=$sum}
  }

  if ($op -eq "nav") {
    [GTJAUtil]::Focus($p.MainWindowHandle)
    $clicked = Click-GTJANav $root $wr $req.label $req.fk
    Start-Sleep -Milliseconds 180
    $sum = Read-GTJASummary $root
    return @{ok=$true; broker="gtja"; nav=$req.label; clicked=$clicked; summary=$sum}
  }

  if ($op -eq "order_step1") {
    $t0 = [DateTime]::UtcNow
    [GTJAUtil]::Focus($p.MainWindowHandle)
    Reset-CacheIfResized $wr
    $cacheKey = $req.side
    $fc = $null
    if ($script:formCache.ContainsKey($cacheKey)) { $fc = $script:formCache[$cacheKey] }

    # Always click cached nav (~40ms) so manual tab switches by the user NEVER cause wrong-tab orders!
    Click-GTJANav $root $wr $req.nav_label $req.fk | Out-Null
    $waitNav = if ($script:currentTab -eq $req.nav_label -and $fc) { 30 } else { 90 }
    $script:currentTab = $req.nav_label
    Start-Sleep -Milliseconds $waitNav

    if (-not $fc) {
      for ($scanTry = 0; $scanTry -lt 3; $scanTry++) {
        $all = $root.FindAll([System.Windows.Automation.TreeScope]::Descendants, [System.Windows.Automation.Condition]::TrueCondition)
        $codeEdit = $null; $priceLbl = $null; $qtyLbl = $null; $submitBtn = $null; $spinners = @()
        foreach ($it in $all) {
          $ct = $it.Current.ControlType.ProgrammaticName.Replace("ControlType.","")
          $nm = $it.Current.Name
          $r = $it.Current.BoundingRectangle
          if ($r.Width -le 0 -or $r.Height -le 0) { continue }
          $rx = $r.X - $wr.X
          $ry = $r.Y - $wr.Y
          if ($ct -eq "Edit" -and $rx -ge 140 -and $rx -le 450 -and $ry -ge 80 -and $ry -le 360 -and -not $codeEdit) { $codeEdit = $it }
          if ($ct -eq "Text" -and $nm -eq "价格" -and -not $priceLbl) { $priceLbl = $it }
          if (($ct -eq "CheckBox" -or $ct -eq "Text") -and $nm -eq "数量" -and -not $qtyLbl) { $qtyLbl = $it }
          if ($ct -eq "Button" -and $nm -eq $req.btn_name -and -not $submitBtn) { $submitBtn = $it }
          if ($ct -eq "Spinner") { $spinners += @{el=$it; r=$r} }
        }
        if ($codeEdit -and $priceLbl -and $qtyLbl -and $submitBtn) {
          $cr = $codeEdit.Current.BoundingRectangle
          $pRY = [int](($priceLbl.Current.BoundingRectangle.Y - $wr.Y) + $priceLbl.Current.BoundingRectangle.Height / 2)
          $qRY = [int](($qtyLbl.Current.BoundingRectangle.Y - $wr.Y) + $qtyLbl.Current.BoundingRectangle.Height / 2)
          $pRX = [int](($cr.X - $wr.X) + 70)
          $qRX = $pRX
          $pSpin = $null; $qSpin = $null
          foreach ($sp in $spinners) {
            $sr = $sp.r
            $sRY = [int](($sr.Y - $wr.Y) + $sr.Height / 2)
            if ([Math]::Abs($sRY - $pRY) -le 14) { $pRX = [int](($sr.X - $wr.X) + $sr.Width * 0.45); $pSpin = $sp.el }
            if ([Math]::Abs($sRY - $qRY) -le 14) { $qRX = [int](($sr.X - $wr.X) + $sr.Width * 0.45); $qSpin = $sp.el }
          }
          $fc = @{
            inputRX   = [int](($cr.X - $wr.X) + 80)
            codeRY    = [int](($cr.Y - $wr.Y) + $cr.Height / 2)
            priceRX   = $pRX
            priceRY   = $pRY
            priceSpin = $pSpin
            qtyRX     = $qRX
            qtyRY     = $qRY
            qtySpin   = $qSpin
            subRX     = [int](($submitBtn.Current.BoundingRectangle.X - $wr.X) + $submitBtn.Current.BoundingRectangle.Width / 2)
            subRY     = [int](($submitBtn.Current.BoundingRectangle.Y - $wr.Y) + $submitBtn.Current.BoundingRectangle.Height / 2)
          }
          $script:formCache[$cacheKey] = $fc
          break
        }
        Start-Sleep -Milliseconds 90
      }
      if (-not $fc) { $script:currentTab = ""; return @{ok=$false; err="gtja form controls incomplete (code/price/qty/submit not all visible)"} }
    }
    $inputX = [int]($wr.X + $fc.inputRX)
    [GTJAUtil]::ClickAt($inputX, [int]($wr.Y + $fc.codeRY))
    [System.Windows.Forms.SendKeys]::SendWait("^a{BACKSPACE}$($req.code)")
    return @{ok=$true; broker="gtja"; stage="step1"; elapsed_ms=[int](([DateTime]::UtcNow - $t0).TotalMilliseconds)}
  }

  if ($op -eq "order_step2") {
    $t0 = [DateTime]::UtcNow
    [GTJAUtil]::Focus($p.MainWindowHandle)
    $fc = $script:formCache[$req.side]
    if (-not $fc) { return @{ok=$false; err="gtja form cache missing for step2"} }
    $r = Fill-GTJAPriceQtyAndSubmit $root $wr $fc $req $p.Id
    return @{
      ok         = $r.ok
      err        = $r.err
      broker     = "gtja"
      side       = $req.side
      code       = $req.code
      price      = $req.price
      qty        = $req.qty
      submitted  = $r.submitted
      dialogs    = $r.dialogs
      elapsed_ms = [int](([DateTime]::UtcNow - $t0).TotalMilliseconds)
    }
  }

  if ($op -eq "order") {
    $t0 = [DateTime]::UtcNow
    [GTJAUtil]::Focus($p.MainWindowHandle)
    Click-GTJANav $root $wr $req.nav_label $req.fk | Out-Null
    Start-Sleep -Milliseconds 150

    Reset-CacheIfResized $wr
    $cacheKey = $req.side
    $fc = $null
    if ($script:formCache.ContainsKey($cacheKey)) {
      $fc = $script:formCache[$cacheKey]
    }
    if (-not $fc) {
      for ($scanTry = 0; $scanTry -lt 3; $scanTry++) {
        $all = $root.FindAll([System.Windows.Automation.TreeScope]::Descendants, [System.Windows.Automation.Condition]::TrueCondition)
        $codeEdit = $null; $priceLbl = $null; $qtyLbl = $null; $submitBtn = $null
        foreach ($it in $all) {
          $ct = $it.Current.ControlType.ProgrammaticName.Replace("ControlType.","")
          $nm = $it.Current.Name
          $r = $it.Current.BoundingRectangle
          if ($r.Width -le 0 -or $r.Height -le 0) { continue }
          $rx = $r.X - $wr.X
          $ry = $r.Y - $wr.Y
          if ($ct -eq "Edit" -and $rx -ge 140 -and $rx -le 450 -and $ry -ge 80 -and $ry -le 360 -and -not $codeEdit) { $codeEdit = $it }
          if ($ct -eq "Text" -and $nm -eq "价格" -and -not $priceLbl) { $priceLbl = $it }
          if (($ct -eq "CheckBox" -or $ct -eq "Text") -and $nm -eq "数量" -and -not $qtyLbl) { $qtyLbl = $it }
          if ($ct -eq "Button" -and $nm -eq $req.btn_name -and -not $submitBtn) { $submitBtn = $it }
        }
        if ($codeEdit -and $priceLbl -and $qtyLbl -and $submitBtn) {
          $cr = $codeEdit.Current.BoundingRectangle
          $fc = @{
            inputRX = [int](($cr.X - $wr.X) + 80)
            codeRY  = [int](($cr.Y - $wr.Y) + $cr.Height / 2)
            priceRY = [int](($priceLbl.Current.BoundingRectangle.Y - $wr.Y) + $priceLbl.Current.BoundingRectangle.Height / 2)
            qtyRY   = [int](($qtyLbl.Current.BoundingRectangle.Y - $wr.Y) + $qtyLbl.Current.BoundingRectangle.Height / 2)
            subRX   = [int](($submitBtn.Current.BoundingRectangle.X - $wr.X) + $submitBtn.Current.BoundingRectangle.Width / 2)
            subRY   = [int](($submitBtn.Current.BoundingRectangle.Y - $wr.Y) + $submitBtn.Current.BoundingRectangle.Height / 2)
          }
          $script:formCache[$cacheKey] = $fc
          break
        }
        Start-Sleep -Milliseconds 120
      }
      if (-not $fc) { $script:currentTab = ""; return @{ok=$false; err="gtja form controls incomplete (code/price/qty/submit not all visible)"} }
    }

    $inputX = [int]($wr.X + $fc.inputRX)
    # 1. Code
    [GTJAUtil]::ClickAt($inputX, [int]($wr.Y + $fc.codeRY))
    [System.Windows.Forms.SendKeys]::SendWait("^a{BACKSPACE}$($req.code)")
    Start-Sleep -Milliseconds 220

    # 2. Price, Qty, Verified Submit
    $r = Fill-GTJAPriceQtyAndSubmit $root $wr $fc $req $p.Id
    $elapsedMs = [int](([DateTime]::UtcNow - $t0).TotalMilliseconds)
    $out = @{
      ok         = $r.ok
      err        = $r.err
      broker     = "gtja"
      side       = $req.side
      code       = $req.code
      price      = $req.price
      qty        = $req.qty
      submitted  = $r.submitted
      dialogs    = $r.dialogs
      elapsed_ms = $elapsedMs
    }
    if (-not $req.fast) {
      $out["summary"] = Read-GTJASummary $root
    }
    return $out
  }

  if ($op -eq "cancel") {
    $t0 = [DateTime]::UtcNow
    [GTJAUtil]::Focus($p.MainWindowHandle)
    Reset-CacheIfResized $wr
    # Always click cached 撤单(F3) nav (~40ms) in case user manually switched tabs
    Click-GTJANav $root $wr "撤单(F3)" "{F3}" | Out-Null
    $script:currentTab = "撤单(F3)"
    Start-Sleep -Milliseconds 110

    $cx = 0; $cy = 0
    if ($script:cancelCache.ContainsKey($req.btn_label)) {
      $cc = $script:cancelCache[$req.btn_label]
      $cx = [int]($wr.X + $cc.rx)
      $cy = [int]($wr.Y + $cc.ry)
    } else {
      $btnCond = New-Object System.Windows.Automation.AndCondition(
        (New-Object System.Windows.Automation.PropertyCondition([System.Windows.Automation.AutomationElement]::ControlTypeProperty, [System.Windows.Automation.ControlType]::Button)),
        (New-Object System.Windows.Automation.PropertyCondition([System.Windows.Automation.AutomationElement]::NameProperty, $req.btn_label))
      )
      $target = $root.FindFirst([System.Windows.Automation.TreeScope]::Descendants, $btnCond)
      if (-not $target) { return @{ok=$false; err="cancel button $($req.btn_label) not found"} }
      $tr = $target.Current.BoundingRectangle
      $rx = [int](($tr.X - $wr.X) + $tr.Width / 2)
      $ry = [int](($tr.Y - $wr.Y) + $tr.Height / 2)
      $script:cancelCache[$req.btn_label] = @{rx=$rx; ry=$ry}
      $cx = [int]($wr.X + $rx)
      $cy = [int]($wr.Y + $ry)
    }
    [GTJAUtil]::ClickAt($cx, $cy)
    $dialogs = @()
    if ($req.confirm_dialog -eq $true) {
      $dialogs = Confirm-GTJADialogs $p.Id 2 28
    }
    $elapsedMs = [int](([DateTime]::UtcNow - $t0).TotalMilliseconds)
    return @{ok=$true; broker="gtja"; clicked=$req.btn_label; dialogs=$dialogs; elapsed_ms=$elapsedMs}
  }

  if ($op -eq "keepalive") {
    # First dismiss any lingering CTradeMessageBox modal (e.g. cancel summary dialog)
    $desktop = [System.Windows.Automation.AutomationElement]::RootElement
    $pidCond = New-Object System.Windows.Automation.PropertyCondition([System.Windows.Automation.AutomationElement]::ProcessIdProperty, $p.Id)
    foreach ($mw in $desktop.FindAll([System.Windows.Automation.TreeScope]::Children, $pidCond)) {
      if ($mw.Current.Name -match "CTradeMessageBox|提示") {
        $mr = $mw.Current.BoundingRectangle
        if ($mr.Width -gt 200 -and $mr.Height -gt 120) {
          [GTJAUtil]::ClickAt([int]($mr.X + $mr.Width / 2), [int]($mr.Y + $mr.Height - 28))
          Start-Sleep -Milliseconds 150
        }
      }
    }
    $btnCond = New-Object System.Windows.Automation.PropertyCondition([System.Windows.Automation.AutomationElement]::ControlTypeProperty, [System.Windows.Automation.ControlType]::Button)
    $btns = $root.FindAll([System.Windows.Automation.TreeScope]::Descendants, $btnCond)
    $unlockBtn = $null; $refreshBtn = $null
    foreach ($e in $btns) {
      $nm = $e.Current.Name
      $r = $e.Current.BoundingRectangle
      if ($r.Width -le 0 -or $r.Height -le 0) { continue }
      if ($nm -like "*解锁*" -and -not $unlockBtn) { $unlockBtn = $e }
      if ($nm -eq "刷新" -and -not $refreshBtn) { $refreshBtn = $e }
    }
    if ($unlockBtn) {
      if (-not $req.pw -or $req.pw -eq "") { return @{status="locked_no_password"} }
      [GTJAUtil]::Focus($p.MainWindowHandle)
      $ur = $unlockBtn.Current.BoundingRectangle
      [GTJAUtil]::ClickAt([int]($ur.X + $ur.Width / 2), [int]($ur.Y + $ur.Height / 2))
      Start-Sleep -Milliseconds 350
      [System.Windows.Forms.SendKeys]::SendWait($req.pw)
      Start-Sleep -Milliseconds 150
      [System.Windows.Forms.SendKeys]::SendWait("{ENTER}")
      Start-Sleep -Milliseconds 650
      $script:navCache = @{}
      $script:formCache = @{}
      $btns2 = $root.FindAll([System.Windows.Automation.TreeScope]::Descendants, $btnCond)
      foreach ($e in $btns2) {
        if ($e.Current.Name -like "*解锁*") { return @{status="unlock_failed"} }
      }
      return @{status="unlocked_auto"}
    }
    if ($refreshBtn) {
      [GTJAUtil]::Focus($p.MainWindowHandle)
      $rr = $refreshBtn.Current.BoundingRectangle
      [GTJAUtil]::ClickAt([int]($rr.X + $rr.Width / 2), [int]($rr.Y + $rr.Height / 2))
      return @{status="ok_click_refresh"}
    }
    return @{status="no_refresh_btn"}
  }

  return @{ok=$false; err="unknown op: $op"}
}

Write-Output "__GTJA_WORKER_READY__"
while ($true) {
  $line = [Console]::In.ReadLine()
  if ($null -eq $line) { break }
  if ($line.Trim() -eq "") { continue }
  try {
    $req = $line | ConvertFrom-Json
    $res = Handle-Req $req
    $json = $res | ConvertTo-Json -Compress -Depth 6
    Write-Output $json
  } catch {
    $errJson = @{ok=$false; err=$_.Exception.Message} | ConvertTo-Json -Compress
    Write-Output $errJson
  }
}
`

// gtjaDismissModalsWin32 rapidly closes any lingering Qt modal (e.g. CTradeMessageBox after cancel)
// using pure Win32 so it never blocks GTJA or overlaps neighboring broker windows.
func gtjaDismissModalsWin32() {
	const wmClose = 0x0010
	pid := findProcessPID("jy.exe")
	if pid == 0 {
		return
	}
	for pass := 0; pass < 2; pass++ {
		found := false
		for _, w := range findTopWindowsByPID(pid, false) {
			if w.Text == "CTradeMessageBox" || w.Text == "撤单" || w.Text == "委托" || w.Text == "提示" || w.Text == "富易" || w.Text == "jy" || w.Class == "Qt5152QWindowToolSaveBits" {
				found = true
				rc := getRect(w.Hwnd)
				if rc.Right-rc.Left > 200 && rc.Bottom-rc.Top > 120 {
					gsForceForegroundFast(w.Hwnd)
					if w.Text == "富易" || w.Text == "jy" || w.Class == "Qt5152QWindowToolSaveBits" {
						gsClickAtFast(rc.Right-55, rc.Bottom-25)
					} else {
						gsClickAtFast((rc.Left+rc.Right)/2, rc.Bottom-28)
					}
				} else {
					procPostMessageW.Call(w.Hwnd, wmClose, 0, 0)
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
		if !found {
			return
		}
	}
}

func (w *gtjaWorker) ensureStartedLocked() error {
	if w.ready && w.cmd != nil && w.cmd.Process != nil {
		return nil
	}
	w.closeLocked()

	scriptDir := os.Getenv("LOCALAPPDATA")
	if scriptDir == "" {
		scriptDir = `C:\hongjing`
	} else {
		scriptDir = filepath.Join(scriptDir, "trade-agent")
	}
	_ = os.MkdirAll(scriptDir, 0755)
	scriptPath := filepath.Join(scriptDir, "gtja_worker.ps1")
	// Write UTF-8 with BOM so Windows PowerShell 5.1 parses Chinese literals cleanly
	bom := []byte{0xEF, 0xBB, 0xBF}
	if err := os.WriteFile(scriptPath, append(bom, []byte(gtjaWorkerScript)...), 0600); err != nil {
		return err
	}

	cmd := exec.Command("powershell", "-NoProfile", "-NoLogo", "-ExecutionPolicy", "Bypass", "-File", scriptPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	rdr := bufio.NewReaderSize(stdout, 512*1024)
	readyCh := make(chan error, 1)
	go func() {
		for {
			line, err := rdr.ReadString('\n')
			if err != nil {
				readyCh <- err
				return
			}
			if strings.Contains(line, "__GTJA_WORKER_READY__") {
				readyCh <- nil
				return
			}
		}
	}()
	select {
	case err := <-readyCh:
		if err != nil {
			_ = cmd.Process.Kill()
			return fmt.Errorf("gtja worker init failed: %v", err)
		}
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		return fmt.Errorf("gtja worker init timeout")
	}

	w.cmd = cmd
	w.stdin = stdin
	w.stdout = rdr
	w.ready = true
	return nil
}

func (w *gtjaWorker) closeLocked() {
	w.ready = false
	if w.stdin != nil {
		_ = w.stdin.Close()
		w.stdin = nil
	}
	if w.cmd != nil && w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
		_, _ = w.cmd.Process.Wait()
	}
	w.cmd = nil
	w.stdout = nil
}

func (w *gtjaWorker) Call(payload map[string]any, timeout time.Duration) (map[string]any, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.ensureStartedLocked(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if _, err := w.stdin.Write(append(raw, '\n')); err != nil {
		w.closeLocked()
		// Retry once after restart
		if err2 := w.ensureStartedLocked(); err2 != nil {
			return nil, err2
		}
		if _, err2 := w.stdin.Write(append(raw, '\n')); err2 != nil {
			w.closeLocked()
			return nil, err2
		}
	}

	type readRes struct {
		line string
		err  error
	}
	ch := make(chan readRes, 1)
	go func() {
		for {
			l, e := w.stdout.ReadString('\n')
			if e != nil {
				ch <- readRes{"", e}
				return
			}
			l = strings.TrimSpace(l)
			if strings.HasPrefix(l, "{") {
				ch <- readRes{l, nil}
				return
			}
		}
	}()

	select {
	case rr := <-ch:
		if rr.err != nil {
			w.closeLocked()
			return nil, fmt.Errorf("gtja worker read error: %v", rr.err)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(rr.line), &parsed); err != nil {
			return nil, fmt.Errorf("gtja worker bad json: %v (%s)", err, rr.line)
		}
		return parsed, nil
	case <-time.After(timeout):
		w.closeLocked()
		return nil, fmt.Errorf("gtja worker timeout after %v", timeout)
	}
}

// Prewarm worker at startup so first order is also instant
func startGTJAWorkerAsync() {
	go func() {
		_, _ = gtjaW.Call(map[string]any{"op": "health"}, 15*time.Second)
	}()
}

// Memory cache for instant <5ms summary queries
type SummaryCache struct {
	mu          sync.RWMutex
	GTJA        map[string]any `json:"gtja,omitempty"`
	GTJAAt      string         `json:"gtja_updated_at,omitempty"`
	Guosheng    map[string]any `json:"guosheng,omitempty"`
	GuoshengAt  string         `json:"guosheng_updated_at,omitempty"`
}

var summaryCache = &SummaryCache{}

func (sc *SummaryCache) SetGTJA(v map[string]any) {
	sc.mu.Lock()
	sc.GTJA = v
	sc.GTJAAt = time.Now().Format(time.RFC3339)
	sc.mu.Unlock()
}

func (sc *SummaryCache) SetGuosheng(v map[string]any) {
	sc.mu.Lock()
	sc.Guosheng = v
	sc.GuoshengAt = time.Now().Format(time.RFC3339)
	sc.mu.Unlock()
}

func (sc *SummaryCache) Snapshot() map[string]any {
	sc.mu.RLock()
	defer sc.mu.RUnlock()
	return map[string]any{
		"ok":                  true,
		"gtja":                sc.GTJA,
		"gtja_updated_at":     sc.GTJAAt,
		"guosheng":            sc.Guosheng,
		"guosheng_updated_at": sc.GuoshengAt,
	}
}

func handleSummary(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, summaryCache.Snapshot())
}

func handleGTJAHealth(w http.ResponseWriter, r *http.Request) {
	res, err := gtjaW.Call(map[string]any{"op": "health"}, 10*time.Second)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	res["version"] = agentVersion
	res["risk"] = riskMgr.Config()
	if online, _ := res["online"].(bool); online {
		summaryCache.SetGTJA(res)
	}
	writeJSON(w, http.StatusOK, res)
}

func gtjaNavKey(tab string) (string, string, error) {
	switch strings.ToLower(strings.TrimSpace(tab)) {
	case "buy", "f1", "买入", "普通买入":
		return "{F1}", "普通买入(F1)", nil
	case "sell", "f2", "卖出", "普通卖出":
		return "{F2}", "普通卖出(F2)", nil
	case "cancel", "f3", "撤单":
		return "{F3}", "撤单(F3)", nil
	case "holdings", "funds", "f4", "持仓", "资金", "资金股票":
		return "{F4}", "资金股票(F4)", nil
	default:
		return "", "", fmt.Errorf("unknown gtja tab %q (use buy|sell|cancel|holdings)", tab)
	}
}

func handleGTJANav(w http.ResponseWriter, r *http.Request) {
	tab := strings.TrimSpace(r.URL.Query().Get("tab"))
	if tab == "" {
		tab = strings.TrimSpace(r.URL.Query().Get("key"))
	}
	fk, label, err := gtjaNavKey(tab)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	res, err := gtjaW.Call(map[string]any{"op": "nav", "fk": fk, "label": label}, 10*time.Second)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type gtjaOrderReq struct {
	Side          string  `json:"side"`
	Code          string  `json:"code"`
	Price         float64 `json:"price"`
	Qty           int     `json:"qty"`
	Confirm       bool    `json:"confirm"`
	ConfirmDialog bool    `json:"confirm_dialog"`
	Fast          bool    `json:"fast"` // skip post-order UIA summary scan for minimum latency
}

func gtjaRunPrefillOrSubmit(req gtjaOrderReq, doSubmit bool) (map[string]any, error) {
	side := strings.ToLower(strings.TrimSpace(req.Side))
	if side == "" {
		side = "buy"
	}
	if side != "buy" && side != "sell" {
		return nil, fmt.Errorf("side must be buy or sell")
	}
	code := strings.TrimSpace(req.Code)
	if len(code) != 6 {
		return nil, fmt.Errorf("code must be 6 digits")
	}
	fk := "{F1}"
	navLabel := "普通买入(F1)"
	btnName := "普通买入"
	if side == "sell" {
		fk = "{F2}"
		navLabel = "普通卖出(F2)"
		btnName = "普通卖出"
	}
	priceStr := ""
	if req.Price > 0 {
		priceStr = fmt.Sprintf("%.2f", req.Price)
	}
	qtyStr := ""
	if req.Qty > 0 {
		qtyStr = strconv.Itoa(req.Qty)
	}
	return gtjaW.Call(map[string]any{
		"op":             "order",
		"side":           side,
		"fk":             fk,
		"nav_label":      navLabel,
		"btn_name":       btnName,
		"code":           code,
		"price":          priceStr,
		"qty":            qtyStr,
		"do_submit":      doSubmit,
		"confirm_dialog": req.ConfirmDialog,
		"fast":           req.Fast,
	}, 15*time.Second)
}

func handleGTJAPrefill(w http.ResponseWriter, r *http.Request) {
	var req gtjaOrderReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": "invalid json: " + err.Error()})
		return
	}
	res, err := gtjaRunPrefillOrSubmit(req, false)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func handleGTJASubmit(w http.ResponseWriter, r *http.Request) {
	var req gtjaOrderReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": "invalid json: " + err.Error()})
		return
	}
	if !req.Confirm {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": "confirm=true is required to submit order"})
		return
	}
	if err := riskMgr.CheckPrefill(req.Side, req.Code, req.Price, req.Qty, ""); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "err": "risk rejected: " + err.Error()})
		return
	}
	res, err := gtjaRunPrefillOrSubmit(req, true)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	riskMgr.LogAudit("gtja_submit", true, map[string]any{"side": req.Side, "code": req.Code, "price": req.Price, "qty": req.Qty}, "")
	writeJSON(w, http.StatusOK, res)
}

func handleGTJAScreenshot(w http.ResponseWriter, r *http.Request) {
	pid := findProcessPID("jy.exe")
	if pid == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "err": "gtja jy.exe not found"})
		return
	}
	tops := findTopWindowsByPID(pid, false)
	var mainHwnd uintptr
	for _, t := range tops {
		if strings.Contains(t.Text, "国泰海通") {
			mainHwnd = t.Hwnd
			break
		}
	}
	if mainHwnd == 0 {
		for _, t := range tops {
			if strings.Contains(t.Class, "Qt5") {
				mainHwnd = t.Hwnd
				break
			}
		}
	}
	if mainHwnd == 0 && len(tops) > 0 {
		mainHwnd = tops[0].Hwnd
	}
	if mainHwnd == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "err": "gtja main window not found"})
		return
	}
	pngBytes, pw, ph, err := captureWindowPNG(mainHwnd)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Image-Width", strconv.Itoa(pw))
	w.Header().Set("X-Image-Height", strconv.Itoa(ph))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(pngBytes)
}

type gtjaCancelReq struct {
	Scope         string `json:"scope"` // "all" (default) | "buy" | "sell"
	Confirm       bool   `json:"confirm"`
	ConfirmDialog bool   `json:"confirm_dialog"`
}

func handleGTJACancel(w http.ResponseWriter, r *http.Request) {
	var req gtjaCancelReq
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	if !req.Confirm {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "err": "confirm=true is required to cancel orders"})
		return
	}
	btnLabel := "全撤(/)"
	switch strings.ToLower(strings.TrimSpace(req.Scope)) {
	case "buy":
		btnLabel = "撤买([)"
	case "sell":
		btnLabel = "撤卖(])"
	}
	res, err := gtjaW.Call(map[string]any{
		"op":             "cancel",
		"btn_label":      btnLabel,
		"confirm_dialog": req.ConfirmDialog,
	}, 12*time.Second)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "err": err.Error()})
		return
	}
	riskMgr.LogAudit("gtja_cancel", true, map[string]any{"scope": req.Scope, "button": btnLabel}, "")
	writeJSON(w, http.StatusOK, res)
}

func gtjaKeepalivePing() string {
	pw, _, _ := credStore.GetBroker("gtja")
	escapedPW := ""
	if pw != "" {
		var b strings.Builder
		for _, ch := range pw {
			switch ch {
			case '+', '^', '%', '~', '(', ')', '{', '}', '[', ']':
				b.WriteByte('{')
				b.WriteRune(ch)
				b.WriteByte('}')
			default:
				b.WriteRune(ch)
			}
		}
		escapedPW = b.String()
	}
	res, err := gtjaW.Call(map[string]any{"op": "keepalive", "pw": escapedPW}, 10*time.Second)
	if err != nil {
		return "err"
	}
	if s, ok := res["status"].(string); ok && s != "" {
		// Refresh memory cache asynchronously after keepalive
		if s == "ok_click_refresh" || s == "unlocked_auto" {
			go func() {
				if h, err := gtjaW.Call(map[string]any{"op": "health"}, 8*time.Second); err == nil {
					if online, _ := h["online"].(bool); online {
						summaryCache.SetGTJA(h)
					}
				}
			}()
		}
		return s
	}
	return "ok"
}
