/** @type {import('next').NextConfig} */
const nextConfig = {
  output: "standalone",
  // Its default looks up advisories online and can fail a build run by a coding agent.
  // Dependabot reports them here.
  experimental: { agentUpgrade: false },
};

export default nextConfig;
