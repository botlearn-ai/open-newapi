from pathlib import Path
import unittest

ROOT = Path(__file__).resolve().parents[2]

class ProductionPublisherContract(unittest.TestCase):
    def test_trusted_native_codebuild_and_partition_credentials(self):
        workflow = (ROOT / '.github/workflows/docker-build.yml').read_text()
        login = (ROOT / '.github/actions/ecr-login/action.yml').read_text()
        self.assertIn("if: github.ref == 'refs/heads/main'", workflow)
        self.assertIn('codebuild-botlearn-runner-cb-hk-${{ github.run_id }}-${{ github.run_attempt }}', workflow)
        self.assertNotIn('self-hosted', workflow)
        self.assertIn('open-newapi-prod-us-publish', workflow)
        self.assertIn("allowed-account-ids: '928112001319'", workflow)
        self.assertIn('unset-current-credentials: true', workflow)
        self.assertNotIn('allow-ambient-credentials:', workflow)
        self.assertNotIn('AWS_US_ACCESS_KEY_ID', workflow)
        self.assertIn('test "$(uname -m)" = aarch64', workflow)
        self.assertNotIn('  push:', workflow)
        self.assertIn('workflow_dispatch:', workflow)
        # US Docker token is retained, but AWS API credentials switch explicitly to CN.
        self.assertLess(workflow.index('Assume dedicated US publisher'), workflow.index('Log in to US ECR'))
        self.assertLess(workflow.index('Log in to US ECR'), workflow.index('Log in to CN ECR'))
        self.assertIn('access-key-id: ${{ secrets.AWS_CN_ACCESS_KEY_ID }}', workflow)
        static = login.split('- name: Configure static AWS credentials', 1)[1].split('- name: Use ambient AWS credentials', 1)[0]
        self.assertIn('unset-current-credentials: true', static)
        self.assertIn('aws-session-token: ${{ inputs.session-token }}', static)
        self.assertIn('elif [ "$ALLOW_AMBIENT_CREDENTIALS" != "true" ]; then', login)
        self.assertIn('EXPECTED_ECR_REGISTRY', login)
        self.assertIn('AUTHENTICATED_ECR_REGISTRY', login)
        self.assertIn('--platform linux/amd64,linux/arm64', workflow)

if __name__ == '__main__':
    unittest.main()
