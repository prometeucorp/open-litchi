import AppKit
import CoreGraphics
import Foundation

// Generates an Apple-hig-aligned Open Litchi .iconset directory using Quiet Studio
// Warm Obsidian + Litchi Rose tokens, ready for `iconutil -c icns`.

let args = CommandLine.arguments
guard args.count >= 2 else {
    fputs("Usage: swift generate-icon.swift <output.iconset>\n", stderr)
    exit(1)
}

let iconsetPath = args[1]
let fm = FileManager.default
try? fm.removeItem(atPath: iconsetPath)
try fm.createDirectory(atPath: iconsetPath, withIntermediateDirectories: true)

func renderIcon(pixelSize: Int) -> Data? {
    let s = CGFloat(pixelSize)
    guard let rep = NSBitmapImageRep(
        bitmapDataPlanes: nil,
        pixelsWide: pixelSize,
        pixelsHigh: pixelSize,
        bitsPerSample: 8,
        samplesPerPixel: 4,
        hasAlpha: true,
        isPlanar: false,
        colorSpaceName: .deviceRGB,
        bytesPerRow: 0,
        bitsPerPixel: 0
    ) else {
        return nil
    }

    NSGraphicsContext.saveGraphicsState()
    guard let nsCtx = NSGraphicsContext(bitmapImageRep: rep) else {
        NSGraphicsContext.restoreGraphicsState()
        return nil
    }
    NSGraphicsContext.current = nsCtx
    let ctx = nsCtx.cgContext
    ctx.setAllowsAntialiasing(true)
    ctx.setShouldAntialias(true)

    let colorSpace = CGColorSpaceCreateDeviceRGB()

    // macOS Big Sur+ squircle inset (~80.5% of 1024 canvas = 824pt centered)
    let pad = s * (100.0 / 1024.0)
    let tileRect = CGRect(x: pad, y: pad, width: s - pad * 2, height: s - pad * 2)
    let cornerRadius = tileRect.width * 0.225
    let squircle = NSBezierPath(roundedRect: tileRect, xRadius: cornerRadius, yRadius: cornerRadius)

    // Subtle exterior ambient drop shadow
    ctx.saveGState()
    ctx.setShadow(
        offset: CGSize(width: 0, height: -s * 0.018),
        blur: s * 0.045,
        color: CGColor(red: 0, green: 0, blue: 0, alpha: 0.46)
    )
    NSColor(calibratedRed: 0.055, green: 0.062, blue: 0.078, alpha: 1.0).setFill()
    squircle.fill()
    ctx.restoreGState()

    // Clip inside squircle for background gradients & glow
    ctx.saveGState()
    squircle.addClip()

    // Warm Obsidian surface gradient (top-left #181C25 -> bottom-right #0B0C10)
    let bgColors = [
        CGColor(red: 0.102, green: 0.118, blue: 0.157, alpha: 1.0),
        CGColor(red: 0.051, green: 0.055, blue: 0.071, alpha: 1.0),
    ] as CFArray
    if let bgGrad = CGGradient(colorsSpace: colorSpace, colors: bgColors, locations: [0.0, 1.0]) {
        ctx.drawLinearGradient(
            bgGrad,
            start: CGPoint(x: tileRect.minX, y: tileRect.maxY),
            end: CGPoint(x: tileRect.maxX, y: tileRect.minY),
            options: []
        )
    }

    // Soft Litchi Rose radial ambient glow behind emblem
    let center = CGPoint(x: s * 0.5, y: s * 0.5)
    let glowColors = [
        CGColor(red: 0.910, green: 0.365, blue: 0.459, alpha: 0.24),
        CGColor(red: 0.910, green: 0.365, blue: 0.459, alpha: 0.0),
    ] as CFArray
    if let glowGrad = CGGradient(colorsSpace: colorSpace, colors: glowColors, locations: [0.0, 1.0]) {
        ctx.drawRadialGradient(
            glowGrad,
            startCenter: center,
            startRadius: 0,
            endCenter: center,
            endRadius: tileRect.width * 0.46,
            options: []
        )
    }

    // Outer hexagonal Litchi mark (matches AppShell LitchiMark proportions)
    let hexR = tileRect.width * 0.305
    let hexPath = CGMutablePath()
    let angles: [CGFloat] = [90, 30, -30, -90, -150, 150].map { $0 * .pi / 180.0 }
    for (idx, angle) in angles.enumerated() {
        let pt = CGPoint(
            x: center.x + hexR * cos(angle),
            y: center.y + hexR * sin(angle)
        )
        if idx == 0 {
            hexPath.move(to: pt)
        } else {
            hexPath.addLine(to: pt)
        }
    }
    hexPath.closeSubpath()

    // Subtle translucent fill inside hexagon
    ctx.saveGState()
    ctx.addPath(hexPath)
    ctx.setFillColor(CGColor(red: 0.910, green: 0.365, blue: 0.459, alpha: 0.09))
    ctx.fillPath()
    ctx.restoreGState()

    // Crisp Litchi Rose hexagon stroke (#F27086 -> #E85D75)
    let strokeWidth = max(1.4, tileRect.width * 0.048)
    ctx.saveGState()
    ctx.addPath(hexPath)
    ctx.setLineWidth(strokeWidth)
    ctx.setLineJoin(.round)
    ctx.setLineCap(.round)
    ctx.replacePathWithStrokedPath()
    ctx.clip()

    let roseGradColors = [
        CGColor(red: 0.965, green: 0.490, blue: 0.573, alpha: 1.0),
        CGColor(red: 0.882, green: 0.322, blue: 0.424, alpha: 1.0),
    ] as CFArray
    if let roseGrad = CGGradient(colorsSpace: colorSpace, colors: roseGradColors, locations: [0.0, 1.0]) {
        ctx.drawLinearGradient(
            roseGrad,
            start: CGPoint(x: center.x, y: center.y + hexR),
            end: CGPoint(x: center.x, y: center.y - hexR),
            options: []
        )
    }
    ctx.restoreGState()

    // Inner halo ring
    let haloR = tileRect.width * 0.138
    let haloRect = CGRect(x: center.x - haloR, y: center.y - haloR, width: haloR * 2, height: haloR * 2)
    ctx.saveGState()
    ctx.setStrokeColor(CGColor(red: 0.949, green: 0.439, blue: 0.525, alpha: 0.30))
    ctx.setLineWidth(max(1.0, tileRect.width * 0.014))
    ctx.strokeEllipse(in: haloRect)
    ctx.restoreGState()

    // Luminous Litchi Rose core sphere
    let coreR = tileRect.width * 0.082
    let coreRect = CGRect(x: center.x - coreR, y: center.y - coreR, width: coreR * 2, height: coreR * 2)
    ctx.saveGState()
    ctx.setShadow(
        offset: .zero,
        blur: tileRect.width * 0.035,
        color: CGColor(red: 0.910, green: 0.365, blue: 0.459, alpha: 0.65)
    )
    ctx.setFillColor(CGColor(red: 0.925, green: 0.388, blue: 0.478, alpha: 1.0))
    ctx.fillEllipse(in: coreRect)
    ctx.restoreGState()

    // Subtle glass inner border along squircle edge
    let insetBorder = tileRect.insetBy(dx: max(0.5, s * 0.002), dy: max(0.5, s * 0.002))
    let borderPath = NSBezierPath(
        roundedRect: insetBorder,
        xRadius: cornerRadius,
        yRadius: cornerRadius
    )
    borderPath.lineWidth = max(1.0, s * 0.0035)
    NSColor(calibratedWhite: 1.0, alpha: 0.11).setStroke()
    borderPath.stroke()

    ctx.restoreGState()
    NSGraphicsContext.restoreGraphicsState()

    return rep.representation(using: .png, properties: [:])
}

let specs: [(name: String, pixels: Int)] = [
    ("icon_16x16.png", 16),
    ("icon_16x16@2x.png", 32),
    ("icon_32x32.png", 32),
    ("icon_32x32@2x.png", 64),
    ("icon_128x128.png", 128),
    ("icon_128x128@2x.png", 256),
    ("icon_256x256.png", 256),
    ("icon_256x256@2x.png", 512),
    ("icon_512x512.png", 512),
    ("icon_512x512@2x.png", 1024),
]

for spec in specs {
    guard let png = renderIcon(pixelSize: spec.pixels) else {
        fputs("Failed to render \(spec.name)\n", stderr)
        exit(1)
    }
    let outURL = URL(fileURLWithPath: iconsetPath).appendingPathComponent(spec.name)
    try png.write(to: outURL)
}
