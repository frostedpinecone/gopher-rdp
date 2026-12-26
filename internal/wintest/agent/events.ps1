# Event window of the gopher-rdp Windows VM, for Windows PowerShell 5.1.
#
# Opens a blue window that covers the top left 400x300 pixels of the screen, stays on top
# and writes each key, character, button and wheel event it receives to events.log beside
# this file, as the X session of the xrdp tests does with xev. -Layout selects the
# keyboard layout the window types with, by its language tag; the session keeps that
# input language afterwards. -RawWheel also counts the wheel input that reaches the
# session with a low-level mouse hook, to tell an event the session never received from
# one this window did not get. The hook changes what it measures: of three clicks sent
# at once this window got two in 2 of 20 turns without the hook and in about one turn in
# three with it, and all three whenever they came 5 ms apart (Windows 11 26H2,
# 2026-12-26). The wintest package starts the window through the agent and stops it by
# its title.
#
# Lines: "pid N", "shown", "layout Tag" (the input language the active window types with,
# each time it changes), with -RawWheel "raw wheel N of M; window N of M" and "raw hwheel
# N of M" (the rotation N of all M wheel events that reached the session since the window
# opened, whichever window got them, and for the vertical wheel what this window has
# counted),
# "key Name" (a key press, by its virtual key's name), "char N" (the character it typed,
# as its code), "button Name X Y" and "release Name X Y" (a button's press and release
# and the pointer's position on the screen), "wheel N" and "hwheel N" (the wheel's
# rotation).
#
# The window is compiled code that only queues lines, and another thread writes them, so
# that it reads its input as fast as it can.

param([string]$Layout = 'en-US', [switch]$RawWheel)

Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
Add-Type -ReferencedAssemblies System.Windows.Forms, System.Drawing -TypeDefinition @'
using System;
using System.Collections.Concurrent;
using System.Diagnostics;
using System.Drawing;
using System.Globalization;
using System.IO;
using System.Runtime.InteropServices;
using System.Text;
using System.Threading;
using System.Windows.Forms;

public class EventForm : Form
{
    private delegate IntPtr HookProc(int code, IntPtr wParam, IntPtr lParam);

    [DllImport("user32.dll")]
    private static extern IntPtr SetWindowsHookEx(int id, HookProc proc, IntPtr module, uint thread);

    [DllImport("user32.dll")]
    private static extern IntPtr CallNextHookEx(IntPtr hook, int code, IntPtr wParam, IntPtr lParam);

    [DllImport("kernel32.dll", CharSet = CharSet.Unicode)]
    private static extern IntPtr GetModuleHandle(string name);

    private const int WM_MOUSEWHEEL = 0x020A;
    private const int WM_MOUSEHWHEEL = 0x020E;

    private readonly BlockingCollection<string> lines = new BlockingCollection<string>();
    private readonly InputLanguage language;
    private readonly System.Windows.Forms.Timer timer = new System.Windows.Forms.Timer();
    private readonly HookProc hookProc;
    private readonly bool rawWheel;
    private IntPtr hook;
    private string reportedLayout = "";

    // Wheel input that reached the session, counted by the low-level hook, and what
    // the timer has reported of it.
    private int rawEvents, rawRotation, rawHorizontalEvents, rawHorizontalRotation;
    private int reportedRaw, reportedRawHorizontal;

    // Vertical wheel events this window received.
    private int windowEvents, windowRotation, reportedWindow;

    public EventForm(string log, string layout, bool rawWheel)
    {
        this.rawWheel = rawWheel;
        Text = "gopher-rdp events";
        FormBorderStyle = FormBorderStyle.None;
        StartPosition = FormStartPosition.Manual;
        Location = new Point(0, 0);
        Size = new Size(400, 300);
        BackColor = Color.FromArgb(0, 128, 255);
        TopMost = true;
        KeyPreview = true;
        language = InputLanguage.FromCulture(CultureInfo.GetCultureInfo(layout));
        File.WriteAllText(log, "pid " + Process.GetCurrentProcess().Id + "\n", new UTF8Encoding(false));
        Thread writer = new Thread(delegate() { Write(log); });
        writer.IsBackground = true;
        writer.Start();
        if (language == null)
        {
            lines.Add("no layout " + layout);
        }
        hookProc = Hook;
        timer.Interval = 100;
        timer.Tick += delegate { Tick(); };
    }

    // Write appends the queued lines to the log. An append fails while something else
    // has the file open, so it is repeated.
    private void Write(string log)
    {
        UTF8Encoding utf8 = new UTF8Encoding(false);
        foreach (string line in lines.GetConsumingEnumerable())
        {
            for (;;)
            {
                try
                {
                    File.AppendAllText(log, line + "\n", utf8);
                    break;
                }
                catch (IOException)
                {
                    Thread.Sleep(10);
                }
            }
        }
    }

    // Hook counts wheel input before Windows gives it to a window. It only counts: a
    // slow low-level hook is skipped.
    private IntPtr Hook(int code, IntPtr wParam, IntPtr lParam)
    {
        if (code >= 0)
        {
            int message = wParam.ToInt32();
            int rotation = (short)(Marshal.ReadInt32(lParam, 8) >> 16); // MSLLHOOKSTRUCT.mouseData
            if (message == WM_MOUSEWHEEL)
            {
                rawEvents++;
                rawRotation += rotation;
            }
            if (message == WM_MOUSEHWHEEL)
            {
                rawHorizontalEvents++;
                rawHorizontalRotation += rotation;
            }
        }
        return CallNextHookEx(hook, code, wParam, lParam);
    }

    // Tick reports the wheel counts that changed. Windows keeps one input language for
    // all windows and gives it to a window some time after that window becomes active,
    // so while the window is active Tick selects its own again whenever it finds
    // another, and reports each language the window then types with.
    private void Tick()
    {
        if (rawWheel && (rawEvents != reportedRaw || windowEvents != reportedWindow))
        {
            reportedRaw = rawEvents;
            reportedWindow = windowEvents;
            lines.Add("raw wheel " + rawRotation + " of " + rawEvents + "; window " + windowRotation + " of " + windowEvents);
        }
        if (rawHorizontalEvents != reportedRawHorizontal)
        {
            reportedRawHorizontal = rawHorizontalEvents;
            lines.Add("raw hwheel " + rawHorizontalRotation + " of " + rawHorizontalEvents);
        }
        if (language == null || Form.ActiveForm != this)
        {
            return;
        }
        InputLanguage current = InputLanguage.CurrentInputLanguage;
        if (current.Handle != language.Handle)
        {
            InputLanguage.CurrentInputLanguage = language;
            current = InputLanguage.CurrentInputLanguage;
        }
        if (current.Culture.Name != reportedLayout)
        {
            reportedLayout = current.Culture.Name;
            lines.Add("layout " + reportedLayout);
        }
    }

    protected override void OnShown(EventArgs e)
    {
        base.OnShown(e);
        Activate();
        if (rawWheel)
        {
            hook = SetWindowsHookEx(14, hookProc, GetModuleHandle(null), 0); // WH_MOUSE_LL
            if (hook == IntPtr.Zero)
            {
                lines.Add("raw unavailable");
            }
        }
        timer.Start();
        lines.Add("shown");
    }

    protected override void OnKeyDown(KeyEventArgs e)
    {
        lines.Add("key " + e.KeyCode);
        base.OnKeyDown(e);
    }

    protected override void OnKeyPress(KeyPressEventArgs e)
    {
        lines.Add("char " + (int)e.KeyChar);
        base.OnKeyPress(e);
    }

    protected override void OnMouseDown(MouseEventArgs e)
    {
        Point at = PointToScreen(e.Location);
        lines.Add("button " + e.Button + " " + at.X + " " + at.Y);
        base.OnMouseDown(e);
    }

    protected override void OnMouseUp(MouseEventArgs e)
    {
        Point at = PointToScreen(e.Location);
        lines.Add("release " + e.Button + " " + at.X + " " + at.Y);
        base.OnMouseUp(e);
    }

    protected override void OnMouseWheel(MouseEventArgs e)
    {
        windowEvents++;
        windowRotation += e.Delta;
        lines.Add("wheel " + e.Delta);
        base.OnMouseWheel(e);
    }

    // Windows Forms has no event for the horizontal wheel.
    protected override void WndProc(ref Message m)
    {
        if (m.Msg == WM_MOUSEHWHEEL)
        {
            lines.Add("hwheel " + (short)((m.WParam.ToInt64() >> 16) & 0xFFFF));
        }
        base.WndProc(ref m);
    }
}
'@

$form = New-Object EventForm (Join-Path $PSScriptRoot 'events.log'), $Layout, $RawWheel.IsPresent
[System.Windows.Forms.Application]::Run($form)
