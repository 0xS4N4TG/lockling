import type { Metadata, Viewport } from "next";
import { Host_Grotesk, JetBrains_Mono } from "next/font/google";
import { BRAND, SITE_URL } from "@/brand";
import { Header } from "@/components/Header";
import { Sprite } from "@/components/Icons";
import "./globals.css";
import "@/components/finder-demo/finder-demo.css";

// Self-hosted at build time by next/font: no request to Google Fonts at runtime.
const host = Host_Grotesk({ subsets: ["latin"], weight: "variable", variable: "--f-host", display: "swap" });
const mono = JetBrains_Mono({ subsets: ["latin"], weight: ["400", "500"], variable: "--f-mono", display: "swap" });

export const metadata: Metadata = {
  metadataBase: new URL(SITE_URL),
  title: {
    default: `${BRAND.name}: an encrypted drive in Finder, stored in your own cloud`,
    template: `%s · ${BRAND.name}`,
  },
  description: `${BRAND.name} is a free, open source Mac app that puts an encrypted drive in the Finder sidebar, backed by your own Google Drive, Dropbox, Cloudflare R2 or Backblaze B2. Files are encrypted on your Mac before upload.`,
  icons: { icon: "/favicon.png", apple: "/icon.png" },
  openGraph: {
    title: `${BRAND.name}: an encrypted drive in Finder`,
    description: "Your own cloud in Finder, encrypted on your Mac before it uploads. Google Drive, Dropbox, Cloudflare R2 or Backblaze B2. Free and open source.",
    siteName: BRAND.name,
    type: "website",
    images: [{ url: "/og.png", width: 1200, height: 630, alt: "Lockling: your cloud, your keys. Google Drive, Dropbox, Cloudflare R2, Backblaze B2" }],
  },
  twitter: {
    card: "summary_large_image",
    images: ["/og.png"],
  },
};

export const viewport: Viewport = {
  themeColor: "#ffffff",
  colorScheme: "light",
};

export default function RootLayout({ children }: { children: React.ReactNode }) {
  return (
    <html lang="en" className={`${host.variable} ${mono.variable}`}>
      <body>
        <a className="skip" href="#main">Skip to content</a>
        <Sprite />
        <Header />
        {children}
      </body>
    </html>
  );
}
