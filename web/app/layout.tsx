import type { Metadata } from 'next';
import type { ReactNode } from 'react';

import { Nav } from '@/components/Nav';
import './globals.css';

export const metadata: Metadata = {
  title: 'IRI Facility API',
  description: 'The IRI Facility API of this HTCondor access point',
};

export default function RootLayout({ children }: { children: ReactNode }) {
  return (
    <html lang="en">
      <body>
        <div className="shell">
          <Nav />
          <div className="content">
            {/* Site-wide notices, such as the site's mode, go here, above every page. */}
            <main>{children}</main>
          </div>
        </div>
      </body>
    </html>
  );
}
